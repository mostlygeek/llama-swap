package server

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// CreateConcurrencyLimitMiddleware caps concurrent inference across all
// models. A full server rejects a request immediately (see issue #1086).
// Callers omit this middleware when the limit is zero.
func CreateConcurrencyLimitMiddleware(limit int, prepare ...chain.Middleware) chain.Middleware {
	slots := make(chan struct{}, limit)
	return func(next http.Handler) http.Handler {
		admit := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(w, r)
			default:
				swaputil.SendError(w, r, swaputil.ConcurrencyLimitError{})
			}
		})
		if len(prepare) == 0 {
			return admit
		}

		// Check before reading the upload, but don't reserve an inference
		// slot for a slow upload. Capacity may change during preparation,
		// so admission above still needs to be atomic.
		prepared := chain.New(prepare...).Then(admit)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(slots) == cap(slots) {
				swaputil.SendError(w, r, swaputil.ConcurrencyLimitError{})
				return
			}
			prepared.ServeHTTP(w, r)
		})
	}
}
