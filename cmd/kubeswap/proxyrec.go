package main

import (
	"bufio"
	"net"
	"net/http"
)

// statusRecorder records whether the response has started, so proxy error
// handling does not write a second status line.
type statusRecorder struct {
	http.ResponseWriter
	wrote bool
}

// WriteHeader Records that the response has started, then forwards the status code.
func (r *statusRecorder) WriteHeader(code int) {
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

// Write Records that the response has started, then writes the body.
func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// Flush implements http.Flusher for streaming responses.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack implements http.Hijacker, which httputil.ReverseProxy needs to pass a
// websocket upgrade through. The connection then no longer belongs to
// net/http, so later proxy errors must not be written to it either.
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(r.ResponseWriter).Hijack()
	if err == nil {
		r.wrote = true
	}
	return conn, brw, err
}
