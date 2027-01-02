// Package async tracks work that outlives the request that started it.
//
// Some APIs answer a create request right away and do the work in the
// background, so the model looks idle while it is busy. A Tracker follows the
// task by polling it, because the client that created it may never come back to
// ask, and says through Task.Done when the model is free again.
//
// The package knows nothing about HTTP or any particular API. An API takes
// part by implementing Backend.
package async

import (
	"cmp"
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// State is where a task is in its life.
type State int

const (
	// Queued tasks wait for the server to start on them.
	Queued State = iota
	Running
	// Completed tasks have a result to collect.
	Completed
	// Failed tasks ended without a result. Their status can still be read.
	Failed
	// Gone tasks are unknown to the server that ran them.
	Gone
)

func (s State) String() string {
	switch s {
	case Queued:
		return "queued"
	case Running:
		return "running"
	case Completed:
		return "completed"
	case Failed:
		return "failed"
	case Gone:
		return "gone"
	}
	return "unknown"
}

// Ended reports whether the server has nothing left to do.
func (s State) Ended() bool { return s != Queued && s != Running }

// Status is what is known about a task. It is comparable.
type Status struct {
	State State
	// Progress is a percentage, or -1 when the server does not report one.
	Progress int
}

// Task is a task being followed by a Tracker.
type Task interface {
	// ID identifies the task to clients.
	ID() string
	// Model is the ID of the model doing the work.
	Model() string
	// Backend is what the task was tracked with.
	Backend() Backend
	// Status is the last known status.
	Status() Status
	// Done is closed when the task no longer needs its model: it ended and
	// its result was collected or given up on, or it was cancelled. Status
	// can say Completed well before that.
	Done() <-chan struct{}
	// Cancel stops the task and forgets it. When the backend needs time to
	// stop, the task is followed until it did. A task that has already ended
	// only stops needing its model; the backend is not asked to delete its
	// result.
	Cancel(ctx context.Context) error
}

// Backend is what an API implements to have its tasks followed.
type Backend interface {
	ID() string
	Model() string
	// Wait is how long the model is needed after the task completed, so that
	// the result can be collected. Zero is without limit.
	Wait() time.Duration
	// Poll asks for the current status. An error means it could not be read;
	// the task is assumed to be running until errors persist.
	Poll(ctx context.Context) (Status, error)
	// Cancel stops the work. It is only called for a task that has not ended.
	// It returns false when the work goes on for a while, in which case Poll
	// must report the end of it.
	Cancel(ctx context.Context) (stopped bool, err error)
}

// Logger is the part of a logger the Tracker writes to.
type Logger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
}

const (
	pollInterval = 2 * time.Second
	// pollTimeout is generous because a server can be slow to answer while
	// it is generating.
	pollTimeout = 30 * time.Second
	// maxPollFailure is how long polls may keep failing before the task is
	// given up on, so a server that stops answering cannot block swapping
	// forever.
	maxPollFailure = 5 * time.Minute
	// retention is how long a finished task can still be looked up.
	retention = 24 * time.Hour
)

// task is the Tracker's Task.
type task struct {
	backend Backend
	tracker *Tracker
	changed func(Status)
	stop    context.CancelFunc

	done      chan struct{}
	closeDone func()
	// collected is done when the result was delivered or the task is no longer
	// followed. Polls use it, so that a slow one does not hold the model.
	collected      context.Context
	closeCollected func()

	// cancelled is set when the work was asked to stop but goes on for a while.
	cancelled atomic.Bool

	mu     sync.Mutex
	status Status
}

func (tk *task) ID() string            { return tk.backend.ID() }
func (tk *task) Model() string         { return tk.backend.Model() }
func (tk *task) Backend() Backend      { return tk.backend }
func (tk *task) Done() <-chan struct{} { return tk.done }

func (tk *task) Status() Status {
	tk.mu.Lock()
	defer tk.mu.Unlock()
	return tk.status
}

func (tk *task) setStatus(status Status) {
	tk.mu.Lock()
	same := tk.status == status
	tk.status = status
	tk.mu.Unlock()
	if !same && tk.changed != nil {
		tk.changed(status)
	}
}

func (tk *task) Cancel(ctx context.Context) error {
	if tk.Status().State.Ended() {
		tk.closeCollected()
		return nil
	}
	stopped, err := tk.backend.Cancel(ctx)
	if err != nil {
		return err
	}
	if stopped {
		tk.tracker.forget(tk)
	} else {
		tk.setCancelled()
	}
	return nil
}

// setCancelled keeps the task from waiting for its result to be collected: the
// work can complete before it gets to stop, and nobody wants that result.
func (tk *task) setCancelled() {
	// Check the status after setting cancelled, as follow does it the other
	// way around.
	tk.cancelled.Store(true)
	if tk.Status().State.Ended() {
		tk.closeCollected()
	}
}

// Tracker follows tasks from creation until they are forgotten.
type Tracker struct {
	logger Logger
	ctx    context.Context
	stop   context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	tasks  map[string]*task
}

func NewTracker(logger Logger) *Tracker {
	ctx, stop := context.WithCancel(context.Background())
	return &Tracker{logger: logger, ctx: ctx, stop: stop, tasks: make(map[string]*task)}
}

// Track follows a task that starts out as status. changed, if not nil, is
// called with each new status, one at a time and never after Done is closed.
// ended, if not nil, is called once, right before Done is closed. Close waits for
// it. A task with the ID of one already tracked replaces it.
func (t *Tracker) Track(backend Backend, status Status, changed func(Status), ended func()) Task {
	ctx, stop := context.WithCancel(t.ctx)
	tk := &task{
		backend: backend,
		tracker: t,
		changed: changed,
		stop:    stop,
		done:    make(chan struct{}),
		status:  status,
	}
	tk.closeDone = sync.OnceFunc(func() {
		if ended != nil {
			ended()
		}
		close(tk.done)
	})
	tk.collected, tk.closeCollected = context.WithCancel(ctx)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		stop()
		tk.closeDone()
		return tk
	}
	if old, ok := t.tasks[tk.ID()]; ok {
		old.stop()
	}
	t.tasks[tk.ID()] = tk
	t.logger.Infof("async task %s: started on model %s", tk.ID(), tk.Model())
	t.wg.Go(func() { t.follow(ctx, tk) })
	return tk
}

// Lookup returns a tracked task, including one that finished recently.
func (t *Tracker) Lookup(id string) (Task, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tk, ok := t.tasks[id]
	if !ok {
		return nil, false
	}
	return tk, true
}

// Collected reports that a task's result was delivered.
func (t *Tracker) Collected(id string) {
	t.mu.Lock()
	tk, ok := t.tasks[id]
	t.mu.Unlock()
	if ok {
		tk.closeCollected()
	}
}

// Cancelled reports that the server was asked to stop a task by other means
// than Task.Cancel. The task is followed until it did.
func (t *Tracker) Cancelled(id string) {
	t.mu.Lock()
	tk, ok := t.tasks[id]
	t.mu.Unlock()
	if ok {
		tk.setCancelled()
	}
}

// Remove forgets a task, for example because it was deleted.
func (t *Tracker) Remove(id string) {
	t.mu.Lock()
	tk, ok := t.tasks[id]
	t.mu.Unlock()
	if ok {
		t.forget(tk)
	}
}

// Close forgets every task and returns once all of them are done.
func (t *Tracker) Close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.stop()
	t.wg.Wait()
}

func (t *Tracker) follow(ctx context.Context, tk *task) {
	defer t.forget(tk)
	defer tk.closeDone()

	state := t.pollUntilEnded(ctx, tk)
	if state == Completed && !tk.cancelled.Load() {
		state = t.waitForCollection(tk)
	}
	if ctx.Err() != nil || state == Gone {
		t.logger.Infof("async task %s: removed, done with model %s", tk.ID(), tk.Model())
		return
	}
	tk.closeDone()
	t.logger.Infof("async task %s: %s, done with model %s", tk.ID(), state, tk.Model())

	select {
	case <-time.After(retention):
	case <-ctx.Done():
	}
}

// waitForCollection returns Completed once the result was collected or its time
// is up. A failed or missing result ends the wait early. Keep polling to
// notice that: the wait may have no limit, and the server can stop or discard
// the result in the meantime.
func (t *Tracker) waitForCollection(tk *task) State {
	ctx := tk.collected
	if wait := tk.backend.Wait(); wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Completed
		case <-ticker.C:
		}
		pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
		status, err := tk.backend.Poll(pollCtx)
		cancel()
		if err != nil {
			continue
		}
		switch status.State {
		case Gone:
			return Gone
		case Failed:
			// A completed result may expire or be cancelled before download.
			tk.setStatus(status)
			return Failed
		}
	}
}

// pollUntilEnded returns the state the task ended in. The state means nothing
// once ctx is done.
func (t *Tracker) pollUntilEnded(ctx context.Context, tk *task) State {
	if state := tk.Status().State; state.Ended() {
		return state
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		// A slow poll must not extend the time allowed without a status.
		pollCtx, cancel := context.WithTimeout(tk.collected, maxPollFailure)
		status, err := t.nextStatus(pollCtx, tk, ticker.C)
		cancel()
		if ctx.Err() != nil {
			return Gone
		}
		if tk.collected.Err() != nil {
			return Completed
		}
		if err != nil {
			t.logger.Warnf("async task %s: status unavailable for %v, no longer waiting for it: %v", tk.ID(), maxPollFailure, err)
			return Failed
		}
		tk.setStatus(status)
		if status.State.Ended() {
			return status.State
		}
	}
}

// nextStatus retries until a poll succeeds or the whole wait expires.
func (t *Tracker) nextStatus(ctx context.Context, tk *task, tick <-chan time.Time) (Status, error) {
	var lastErr error
	for {
		select {
		case <-ctx.Done():
		case <-tick:
		}
		// A tick may be waiting when a slow poll times out.
		if err := ctx.Err(); err != nil {
			return Status{}, cmp.Or(lastErr, err)
		}

		pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
		status, err := tk.backend.Poll(pollCtx)
		cancel()
		if err == nil {
			return status, ctx.Err()
		}
		lastErr = err
		t.logger.Debugf("async task %s: reading status: %v", tk.ID(), err)
	}
}

// forget stops following tk and drops it, unless another task has taken its ID.
func (t *Tracker) forget(tk *task) {
	tk.stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tasks[tk.ID()] == tk {
		delete(t.tasks, tk.ID())
	}
}
