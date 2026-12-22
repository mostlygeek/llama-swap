package server

import (
	"bytes"
	"io"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// memBody aliases the shared buffered-body type so the passthrough read and
// the metrics middleware agree on what "already read" means.
type memBody = swaputil.MemBody

func newMemBody(b []byte) memBody { return swaputil.NewMemBody(b) }

// serveLocalPassthrough dispatches a passthrough request (/upstream, /comfyui,
// /audiocpp) to the local router after reading its body.
func (s *Server) serveLocalPassthrough(w http.ResponseWriter, r *http.Request) {
	// Defense-in-depth: every caller already checked its model's lock; this
	// covers a pause landing between that check and the body read below, so
	// a paused server never waits on an upload it will turn away.
	if s.locks.Check(lock.All) != nil {
		swaputil.SendError(w, r, swaputil.ErrInferencePaused)
		return
	}
	if err := readPassthroughBody(r, s.cfg.MaxRequestBodyBytes()); err != nil {
		if r.Context().Err() != nil {
			return
		}
		swaputil.SendResponse(w, r, http.StatusBadRequest, "error reading request body: "+err.Error())
		return
	}
	s.local.ServeHTTP(w, r)
}

// readPassthroughBody reads a request body of up to maxBytes into memory.
//
// net/http only watches an HTTP/1.x connection for a client that hangs up
// once the handler has read the request body to EOF. The model routes read the
// body to find the model, but a passthrough request names its model in the URL,
// so its body stayed unread while it waited for a model swap: the request
// context was never cancelled and the request was forwarded after its client
// had gone (#1415). HTTP/2 cancels the context of a stream its client resets
// or abandons without that, so its body is left to stream, as is one the
// metrics middleware already read for a capture.
//
// A larger body is not held in memory. What was read is put back in front of
// the rest and streamed to the upstream as before, so for such a body a client
// that hangs up is only noticed once forwarding starts.
func readPassthroughBody(r *http.Request, maxBytes int64) error {
	if r.ProtoMajor >= 2 || r.Body == nil || r.Body == http.NoBody || r.ContentLength > maxBytes {
		return nil
	}
	if _, ok := r.Body.(memBody); ok {
		return nil
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) <= maxBytes {
		r.Body = newMemBody(buf)
		return nil
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(buf), r.Body), r.Body}
	return nil
}
