package server

import (
	"context"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"golang.org/x/sync/semaphore"
)

// CreateConcurrencyLimitMiddleware returns middleware that caps the number of
// inference requests served at once across all models, using a weighted
// semaphore. A request that cannot acquire a slot is rejected immediately
// with a 429 rather than queued (see issue #1086). Callers must not add this
// middleware when limit <= 0; there is no "no limit" mode here.
func CreateConcurrencyLimitMiddleware(limit int) chain.Middleware {
	type slotKey struct{}
	sem := semaphore.NewWeighted(int64(limit))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Tailcat enters this same chain after checking the model. It
			// already holds one slot for the duration of the request.
			if r.Context().Value(slotKey{}) == sem {
				next.ServeHTTP(w, r)
				return
			}
			if !sem.TryAcquire(1) {
				swaputil.SendError(w, r, swaputil.ConcurrencyLimitError{})
				return
			}
			defer sem.Release(1)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), slotKey{}, sem)))
		})
	}
}
