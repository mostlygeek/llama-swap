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
	late    *lateRequests
	since   time.Time
	exited  <-chan struct{}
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

func (l *Lease) begin(p process.Process, late *lateRequests, serveDone func()) {
	releaseProcess := p.Hold()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.holders = 1
	l.process = p
	l.late = late
	st := p.Status()
	l.since = st.ReadySince
	l.exited = st.Exited
	l.end = func() {
		releaseProcess()
		serveDone()
	}
}

// Exited closes when the command that served this request exits. It is
// nil if the lease never began or the process has no command.
func (l *Lease) Exited() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.exited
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

// Serve sends another request to the same process, which a swap does not stop
// until the request is done, even one made after the lease ended. It bypasses
// the scheduler: it needs no concurrency slot, never waits and never starts a
// model. It reports false, with nothing written to w, when the process stopped
// or is about to be swapped out.
func (l *Lease) Serve(w http.ResponseWriter, r *http.Request) bool {
	l.mu.Lock()
	p, late := l.process, l.late
	l.mu.Unlock()
	if p == nil {
		return false
	}
	if l.retain() {
		defer l.Release()
	} else if late.enter() {
		defer late.leave()
	} else {
		return false
	}
	// Checked last: from here on only an explicit unload stops the process.
	if !l.Active() {
		return false
	}
	setLocalHint(r, p)
	p.ServeHTTP(w, r)
	return true
}

// retain adds a holder, which must call Release too. It reports false when the
// lease has already ended.
func (l *Lease) retain() bool {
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

// lateRequests counts the requests served by one model through leases that have
// ended. The scheduler does not know of them, so a swap that is about to stop
// the model waits for them itself.
type lateRequests struct {
	exited <-chan struct{}
	mu     sync.Mutex
	count  int
	closed bool
	idle   chan struct{}
}

// enter reports false while a swap is stopping the model.
func (l *lateRequests) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.count++
	return true
}

func (l *lateRequests) leave() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.count--
	if l.count == 0 && l.idle != nil {
		close(l.idle)
		l.idle = nil
	}
}

// drain waits until current requests finish, their command exits, or the
// swap is cancelled. Call reopen after stopping the model or cancelling.
func (l *lateRequests) drain(ctx context.Context) {
	l.mu.Lock()
	l.closed = true
	if l.count == 0 {
		l.mu.Unlock()
		return
	}
	idle := make(chan struct{})
	l.idle = idle
	l.mu.Unlock()
	select {
	case <-idle:
	case <-l.exited:
	case <-ctx.Done():
	}
}

func (l *lateRequests) reopen() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = false
	l.idle = nil
}
