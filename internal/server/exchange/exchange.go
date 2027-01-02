// Package exchange lets server code observe a response while it is sent.
//
// A Writer takes the place of a request's http.ResponseWriter, so handlers
// below it need not know about it. What it sends to the client it also shows
// to its observers, in the order the client gets it. Observers only look: they
// cannot change or drop a byte.
//
// The package knows nothing about tokens, captures or activity. A user takes
// part by implementing Observer, or ConnObserver for connections that are
// hijacked.
package exchange

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Observer is shown a response. Its methods run on the goroutine writing the
// response, never at the same time, and hold up the client while they run.
type Observer interface {
	// Header is called once with the final status, before the headers are
	// sent. 1xx interim statuses are not reported.
	Header(status int, h http.Header)
	// Data is called with each piece of the body the client was sent. p is
	// only valid during the call.
	Data(p []byte)
}

// ConnObserver is shown a connection a handler hijacked, such as a websocket.
// The two directions are usually copied by different goroutines, so its
// methods may run at the same time. The slices are only valid during the call.
type ConnObserver interface {
	// ClientData is called with bytes read from the client.
	ClientData(p []byte)
	// ServerData is called with bytes sent to the client.
	ServerData(p []byte)
}

// Writer is an http.ResponseWriter that shows the response to its observers.
//
// It deliberately has no Unwrap or ReadFrom: either would let bytes reach the
// client without passing the observers.
type Writer struct {
	http.ResponseWriter
	status        int
	wroteHeader   bool
	aborted       bool
	observers     []Observer
	connObservers []ConnObserver
}

// Wrap returns a Writer sending to w. If w already is one it is returned
// as is, so middleware can each attach observers to the same Writer.
func Wrap(w http.ResponseWriter) *Writer {
	if ex, ok := w.(*Writer); ok {
		return ex
	}
	return &Writer{ResponseWriter: w, status: http.StatusOK}
}

// Attach adds an observer. Attach before the response starts: an observer is
// not shown what was sent earlier.
func (w *Writer) Attach(o Observer) { w.observers = append(w.observers, o) }

// AttachConn adds an observer for the connection Hijack returns. Attach before
// the connection is hijacked.
func (w *Writer) AttachConn(o ConnObserver) { w.connObservers = append(w.connObservers, o) }

// Status is the response status: 200 until another one is written or marked.
func (w *Writer) Status() int { return w.status }

// WroteHeader reports whether a response status reached the client.
func (w *Writer) WroteHeader() bool { return w.wroteHeader }

// SetWriteDeadline lets a cancelled request interrupt a blocked write.
// Forward only the deadline so response bytes still reach every observer.
func (w *Writer) SetWriteDeadline(t time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(t)
}

// MarkStatus records code without writing to the client, and forwards it so
// every recorder in the chain agrees. See swaputil.StatusMarker.
// MarkAborted implements swaputil.AbortMarker.
func (w *Writer) MarkAborted() { w.aborted = true }

// Aborted reports whether the response ended before it was complete.
func (w *Writer) Aborted() bool { return w.aborted }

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
	for _, o := range w.observers {
		o.Header(code, w.Header())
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
		for _, o := range w.observers {
			o.Data(p[:n])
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
	if len(w.connObservers) > 0 {
		conn = &observedConn{Conn: conn, observers: w.connObservers}
	}
	return conn, brw, nil
}

// observedConn is a hijacked client connection shown to ConnObservers.
type observedConn struct {
	net.Conn
	observers []ConnObserver
}

func (c *observedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		for _, o := range c.observers {
			o.ClientData(p[:n])
		}
	}
	return n, err
}

func (c *observedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		for _, o := range c.observers {
			o.ServerData(p[:n])
		}
	}
	return n, err
}
