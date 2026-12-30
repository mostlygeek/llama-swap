package server

import (
	"bytes"
	"fmt"
	"net/http"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
	"github.com/mostlygeek/llama-swap/internal/server/usage"
)

// responseTap collects what metricsMonitor.record needs from a metered
// response. Usage is read from an event stream while it passes. The body is
// kept only when something will read it at the end: the capture, a JSON
// document's usage, an error message, or decompression.
type responseTap struct {
	ex      *exchange.Writer
	path    string
	start   time.Time
	hint    *hint.Request
	capture bool // the capture stores the response body

	stream *usage.Stream // nil unless usage is read from a stream
	keep   bool
	body   bytes.Buffer
	size   int64 // body bytes sent, kept or not
}

func newResponseTap(ex *exchange.Writer, path string, h *hint.Request, capture bool) *responseTap {
	return &responseTap{ex: ex, path: path, start: time.Now(), hint: h, capture: capture}
}

// Header implements exchange.Tap.
func (t *responseTap) Header(status int, h http.Header) {
	if status != http.StatusOK || h.Get("Content-Encoding") != "" {
		t.keep = true
		return
	}
	t.keep = t.capture
	switch usage.FormatOf(h.Get("Content-Type")) {
	case usage.FormatStream:
		t.stream = usage.NewStream(t.path, t.start, t.upstream)
	case usage.FormatJSON:
		t.keep = true
	}
}

// Data implements exchange.Tap.
func (t *responseTap) Data(p []byte) {
	t.size += int64(len(p))
	if t.stream != nil {
		t.stream.Write(p)
	}
	if t.keep {
		t.body.Write(p)
	}
}

// upstream reports the server answering the request, once the router has
// picked one.
func (t *responseTap) upstream() (hint.Upstream, bool) {
	return t.hint.Upstream, t.hint.Route != hint.RouteNone
}

// decodedBody returns the kept body, decompressed when the upstream set a
// Content-Encoding we recognize.
func (t *responseTap) decodedBody() ([]byte, error) {
	encoding := t.ex.Header().Get("Content-Encoding")
	if encoding == "" {
		return t.body.Bytes(), nil
	}
	// The loading messages went out uncompressed before the upstream
	// answered with a compressed body.
	if t.stream != nil {
		return nil, fmt.Errorf("%s body follows uncompressed data", encoding)
	}
	if t.body.Len() == 0 {
		return nil, nil
	}
	return decompressBody(t.body.Bytes(), encoding)
}
