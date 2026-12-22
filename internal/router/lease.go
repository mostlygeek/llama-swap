package router

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// Lease lets the work a request started outlive the request. The model stays
// in flight after the handler returned: it is not swapped out, does not reach
// its TTL, and the request keeps its slot of the concurrency limit. An
// explicit unload still stops the model: check Active.
//
// A lease begins when the router serves the request it was made for. Whoever
// made it must call Release, whether or not it began.
type Lease struct {
	mu      sync.Mutex
	holders int
	process process.Process
	since   time.Time
	end     func()
}

type leaseKey struct{}

// WithLease returns r with a lease that begins once a local model serves it.
func WithLease(r *http.Request) (*http.Request, *Lease) {
	l := &Lease{}
	return r.WithContext(context.WithValue(r.Context(), leaseKey{}, l)), l
}

func leaseFrom(ctx context.Context) *Lease {
	l, _ := ctx.Value(leaseKey{}).(*Lease)
	return l
}

func (l *Lease) begin(p process.Process, serveDone func()) {
	releaseProcess := p.Hold()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holders = 1
	l.process = p
	l.since = p.Status().ReadySince
	l.end = func() {
		releaseProcess()
		serveDone()
	}
}

// Active reports whether the process that served the request is still running.
// It is false for good once that process stops, even if the model restarts.
// It does not depend on Release.
func (l *Lease) Active() bool {
	l.mu.Lock()
	p, since := l.process, l.since
	l.mu.Unlock()
	if p == nil {
		return false
	}
	st := p.Status()
	return st.State == process.StateReady && st.ReadySince.Equal(since)
}

// ServeHTTP sends another request to the same process. It bypasses the
// scheduler, so it never waits in the queue or starts a model.
func (l *Lease) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	p := l.process
	l.mu.Unlock()
	setLocalHint(r, p)
	p.ServeHTTP(w, r)
}

// Retain adds a holder, which must call Release too. It reports false when the
// lease has already ended.
func (l *Lease) Retain() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holders == 0 {
		return false
	}
	l.holders++
	return true
}

// Release ends the lease once every holder has called it.
func (l *Lease) Release() {
	l.mu.Lock()
	if l.holders == 0 {
		l.mu.Unlock()
		return
	}
	l.holders--
	last := l.holders == 0
	l.mu.Unlock()
	if last {
		l.end()
	}
}
