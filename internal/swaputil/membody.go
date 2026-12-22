package swaputil

import (
	"bytes"
	"io"
	"net/http"
)

// MemBody is a request body that has been fully read and is held in memory.
// Code that restores a body after reading it wraps it in this type so later
// stages can tell a body that is safe to re-read (no network behind it) from
// one that still streams from a connection.
type MemBody struct{ *bytes.Reader }

// NewMemBody wraps b as an in-memory request body.
func NewMemBody(b []byte) MemBody { return MemBody{bytes.NewReader(b)} }

// Close implements io.Closer. An in-memory body holds nothing to release.
func (MemBody) Close() error { return nil }

// IsMemBody reports whether the request's body is a fully buffered in-memory
// body that is safe to read again.
func IsMemBody(r *http.Request) bool {
	if r == nil || r.Body == nil {
		return false
	}
	_, ok := r.Body.(MemBody)
	return ok
}

// ReadBufferedBody re-reads a request body that is already held in memory,
// returning at most maxBytes+1 bytes so a caller can detect truncation. The
// body's read position is unchanged: the read is non-destructive. A body
// that is not a MemBody returns nil: streaming bodies must not be consumed
// speculatively.
func ReadBufferedBody(r *http.Request, maxBytes int64) []byte {
	if !IsMemBody(r) {
		return nil
	}
	mb := r.Body.(MemBody)
	if _, err := mb.Seek(0, io.SeekStart); err != nil {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(mb, maxBytes+1))
	// Restore the position so a later reader sees the same bytes.
	_, _ = mb.Seek(0, io.SeekStart)
	if err != nil {
		return nil
	}
	return buf
}
