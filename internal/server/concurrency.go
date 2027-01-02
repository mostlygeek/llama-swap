package server

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"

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
	sem := semaphore.NewWeighted(int64(limit))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sem.TryAcquire(1) {
				swaputil.SendError(w, r, swaputil.ConcurrencyLimitError{})
				return
			}
			if isGenerationCreate(r) {
				slot := &generationSlot{sem: sem}
				slot.holders.Store(1)
				defer slot.release()
				r = r.WithContext(context.WithValue(r.Context(), generationSlotKey{}, slot))
			} else {
				defer sem.Release(1)
			}
			next.ServeHTTP(w, r)
		})
	}
}

type generationSlotKey struct{}

// The create request and its background job share one global slot. Either
// can finish first, including when a client is slow to read the job ID.
type generationSlot struct {
	sem     *semaphore.Weighted
	holders atomic.Int32
}

func (s *generationSlot) release() {
	if s.holders.Add(-1) == 0 {
		s.sem.Release(1)
	}
}

func holdGenerationSlot(ctx context.Context) func() {
	slot, _ := ctx.Value(generationSlotKey{}).(*generationSlot)
	if slot == nil {
		return func() {}
	}
	slot.holders.Add(1)
	return sync.OnceFunc(slot.release)
}
