// Package exchange lets server code observe a response while it is sent.
//
// A Writer takes the place of a request's http.ResponseWriter, so handlers
// below it need not know about it. What it sends to the client it also shows
// to its taps, in the order the client gets it. Taps only observe: they
// cannot change or drop a byte.
//
// The package knows nothing about tokens, captures or activity. A user takes
// part by implementing Tap, or ConnTap for connections that are hijacked.
package exchange

import (
	"bufio"
	"fmt"
	"net"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Tap observes a response. Its methods run on the goroutine writing the
// response, never at the same time, and hold up the client while they run.
type Tap interface {
	// Header is called once with the final status, before the headers are
	// sent. 1xx interim statuses are not reported.
	Header(status int, h http.Header)
	// Data is called with each piece of the body the client was sent. p is
	// only valid during the call.
	Data(p []byte)
}

// ConnTap observes a connection a handler hijacked, such as a websocket. The
// two directions are usually copied by different goroutines, so its methods
// may run at the same time. The slices are only valid during the call.
type ConnTap interface {
	// ClientData is called with bytes read from the client.
	ClientData(p []byte)
	// ServerData is called with bytes sent to the client.
	ServerData(p []byte)
}

// Writer is an http.ResponseWriter that shows the response to its taps.
//
// It deliberately has no Unwrap or ReadFrom: either would let bytes reach the
// client without passing the taps.
type Writer struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	taps        []Tap
	connTaps    []ConnTap
}

// Wrap returns a Writer sending to w. If w already is one it is returned
// as is, so middleware can each attach taps to the same Writer.
func Wrap(w http.ResponseWriter) *Writer {
	if ex, ok := w.(*Writer); ok {
		return ex
	}
	return &Writer{ResponseWriter: w, status: http.StatusOK}
}

// Attach adds a tap. Attach before the response starts: a tap is not shown
// what was sent earlier.
func (w *Writer) Attach(t Tap) { w.taps = append(w.taps, t) }

// AttachConn adds a tap for the connection Hijack returns. Attach before the
// connection is hijacked.
func (w *Writer) AttachConn(t ConnTap) { w.connTaps = append(w.connTaps, t) }

// Status is the response status: 200 until another one is written or marked.
func (w *Writer) Status() int { return w.status }

// WroteHeader reports whether a response status reached the client.
func (w *Writer) WroteHeader() bool { return w.wroteHeader }

// MarkStatus records code without writing to the client, and forwards it so
// every recorder in the chain agrees. See swaputil.StatusMarker.
func (w *Writer) MarkStatus(code int) {
	w.status = code
	if marker, ok := w.ResponseWriter.(swaputil.StatusMarker); ok {
		marker.MarkStatus(code)
	}
}

func (w *Writer) WriteHeader(code int) {
	// 1xx interim responses (e.g. 100 Continue) precede the real status.
	if swaputil.IsInformationalStatus(code) {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code
	for _, t := range w.taps {
		t.Header(code, w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *Writer) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	// After a protocol upgrade the bytes are framed data, not a body.
	if n > 0 && w.status != http.StatusSwitchingProtocols {
		for _, t := range w.taps {
			t.Data(p[:n])
		}
	}
	return n, err
}

// Flush forwards to the underlying writer so streaming responses still flush.
func (w *Writer) Flush() {
	f, ok := w.ResponseWriter.(http.Flusher)
	if !ok {
		return
	}
	// Flushing commits the implicit 200, so the response has started even if
	// nothing wrote a header. The client-closed sentinel must not overwrite it.
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	f.Flush()
}

// Hijack forwards to the underlying writer so httputil.ReverseProxy can take
// over the connection for websocket upgrades.
func (w *Writer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return conn, brw, err
	}
	// ReverseProxy hijacks only once the upstream has agreed to switch
	// protocols, and writes that 101 straight to the connection rather than
	// through WriteHeader, so note it here.
	w.status = http.StatusSwitchingProtocols
	w.wroteHeader = true
	if len(w.connTaps) > 0 {
		conn = &tappedConn{Conn: conn, taps: w.connTaps}
	}
	return conn, brw, nil
}

// tappedConn is a hijacked client connection shown to ConnTaps.
type tappedConn struct {
	net.Conn
	taps []ConnTap
}

func (c *tappedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		for _, t := range c.taps {
			t.ClientData(p[:n])
		}
	}
	return n, err
}

func (c *tappedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		for _, t := range c.taps {
			t.ServerData(p[:n])
		}
	}
	return n, err
}
