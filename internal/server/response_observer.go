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

// responseObserver collects what metricsMonitor.record needs from a metered
// response. Usage is read from an event stream while it passes. The body is
// kept only when something will read it at the end: the capture, a JSON
// document's usage, an error message, or decompression.
type responseObserver struct {
	ex      *exchange.Writer
	path    string
	start   time.Time
	hint    *hint.Request
	capture bool // the capture stores the response body
	noUsage bool // a successful response has no usage to read

	stream *usage.Stream // nil unless usage is read from a stream
	keep   bool
	body   bytes.Buffer
	size   int64 // body bytes sent, kept or not
}

func newResponseObserver(ex *exchange.Writer, path string, h *hint.Request, capture bool) *responseObserver {
	return &responseObserver{ex: ex, path: path, start: time.Now(), hint: h, capture: capture}
}

// Header implements exchange.Observer.
func (o *responseObserver) Header(status int, h http.Header) {
	if status == http.StatusOK && o.noUsage {
		o.keep = o.capture
		return
	}
	if status != http.StatusOK || h.Get("Content-Encoding") != "" {
		o.keep = true
		return
	}
	o.keep = o.capture
	switch usage.FormatOf(h.Get("Content-Type")) {
	case usage.FormatStream:
		o.stream = usage.NewStream(o.path, o.start, o.upstream)
	case usage.FormatJSON:
		o.keep = true
	}
}

// Data implements exchange.Observer.
func (o *responseObserver) Data(p []byte) {
	o.size += int64(len(p))
	if o.stream != nil {
		o.stream.Write(p)
	}
	if o.keep {
		o.body.Write(p)
	}
}

// upstream reports the server answering the request, once the router has
// picked one.
func (o *responseObserver) upstream() (hint.Upstream, bool) {
	return o.hint.Upstream, o.hint.Route != hint.RouteNone
}

// decodedBody returns the kept body, decompressed when the upstream set a
// Content-Encoding we recognize.
func (o *responseObserver) decodedBody() ([]byte, error) {
	encoding := o.ex.Header().Get("Content-Encoding")
	if encoding == "" {
		return o.body.Bytes(), nil
	}
	// The loading messages went out uncompressed before the upstream
	// answered with a compressed body.
	if o.stream != nil {
		return nil, fmt.Errorf("%s body follows uncompressed data", encoding)
	}
	if o.body.Len() == 0 {
		return nil, nil
	}
	return decompressBody(o.body.Bytes(), encoding)
}
