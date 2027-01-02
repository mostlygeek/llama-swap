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
	// Remove forgets this task without cancelling its work on the backend.
	Remove()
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
	// Under tracker.mu, stop cancels polling or stops the retention timer.
	stop func()

	done      chan struct{}
	closeDone func()
	// collected is done when the result was delivered or the task is no longer
	// followed. Polls and cancellation requests must not outlive that wait.
	collected      context.Context
	closeCollected func()

	// Keep following an unfinished task, but skip waiting for a download.
	skipCollection atomic.Bool

	mu     sync.Mutex
	status Status
}

func (tk *task) ID() string            { return tk.backend.ID() }
func (tk *task) Model() string         { return tk.backend.Model() }
func (tk *task) Backend() Backend      { return tk.backend }
func (tk *task) Done() <-chan struct{} { return tk.done }

func (tk *task) Remove() { tk.tracker.forget(tk) }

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
	if tk.Status().State.Ended() || tk.collected.Err() != nil {
		tk.closeCollected()
		return nil
	}
	// The backend request also holds the model. A poll may find the job
	// gone while the cancellation is still waiting for a response.
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(tk.collected, cancel)
	defer stop()
	stopped, err := tk.backend.Cancel(request)
	if tk.collected.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if stopped {
		tk.Remove()
	} else {
		tk.stopWaiting()
	}
	return nil
}

// Set the flag before checking the status. follow checks them in reverse.
func (tk *task) stopWaiting() {
	tk.skipCollection.Store(true)
	if tk.Status().State.Ended() {
		tk.closeCollected()
	}
}

// Tracker follows tasks from creation until they are forgotten.
type Tracker struct {
	logger Logger
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	draining bool
	tasks    map[string]*task
}

func NewTracker(logger Logger) *Tracker {
	return &Tracker{logger: logger, tasks: make(map[string]*task)}
}

// Track follows a task that starts out as status. changed, if not nil, is
// called with each new status, one at a time and never after Done is closed.
// ended, if not nil, is called once, right before Done is closed. Close waits for
// it. A task with the ID of one already tracked replaces it.
func (t *Tracker) Track(backend Backend, status Status, changed func(Status), ended func()) Task {
	ctx, stop := context.WithCancel(context.Background())
	tk := &task{
		backend: backend,
		tracker: t,
		changed: changed,
		stop:    stop,
		done:    make(chan struct{}),
		status:  status,
	}
	tk.collected, tk.closeCollected = context.WithCancel(ctx)
	tk.closeDone = sync.OnceFunc(func() {
		tk.closeCollected()
		if ended != nil {
			ended()
		}
		close(tk.done)
	})

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		stop()
		tk.closeDone()
		return tk
	}
	if t.draining {
		tk.stopWaiting()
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
		tk.stopWaiting()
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

// Drain keeps following active jobs but stops waiting for future downloads.
// A create request already in progress can register its job after Drain.
func (t *Tracker) Drain() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.draining {
		return
	}
	t.draining = true
	for _, tk := range t.tasks {
		tk.stopWaiting()
	}
}

// Close forgets every task and returns once all of them are done.
func (t *Tracker) Close() {
	t.mu.Lock()
	t.closed = true
	for _, tk := range t.tasks {
		tk.stop()
	}
	clear(t.tasks)
	t.mu.Unlock()
	t.wg.Wait()
}

func (t *Tracker) follow(ctx context.Context, tk *task) {
	defer tk.closeDone()

	state := t.pollUntilEnded(ctx, tk)
	if state == Completed && !tk.skipCollection.Load() {
		state = t.waitForCollection(tk)
	}
	if ctx.Err() != nil || state == Gone {
		t.forget(tk)
		t.logger.Infof("async task %s: removed, done with model %s", tk.ID(), tk.Model())
		return
	}
	tk.closeDone()
	t.logger.Infof("async task %s: %s, done with model %s", tk.ID(), state, tk.Model())

	// Retain the result without parking a goroutine for each finished
	// task. Removal or replacement may have already ended this task.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tasks[tk.ID()] == tk {
		tk.stop()
		timer := time.AfterFunc(retention, func() { t.forget(tk) })
		tk.stop = func() { timer.Stop() }
	}
}

// waitForCollection returns Completed once the result was collected or its time
// is up, or Gone when there is nothing left to collect. It keeps polling to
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
		if err == nil && status.State == Gone {
			return Gone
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

	lastAnswer := time.Now()
	for {
		select {
		case <-tk.collected.Done():
			return Completed
		case <-ticker.C:
		}

		pollCtx, cancel := context.WithTimeout(tk.collected, pollTimeout)
		status, err := tk.backend.Poll(pollCtx)
		cancel()
		if ctx.Err() != nil {
			return Gone
		}
		if err == nil {
			lastAnswer = time.Now()
			tk.setStatus(status)
			if status.State.Ended() {
				return status.State
			}
			continue
		}
		t.logger.Debugf("async task %s: reading status: %v", tk.ID(), err)
		if time.Since(lastAnswer) >= maxPollFailure {
			t.logger.Warnf("async task %s: status unavailable for %v, no longer waiting for it: %v", tk.ID(), maxPollFailure, err)
			return Failed
		}
	}
}

// forget stops following tk and drops it, unless another task has taken its ID.
func (t *Tracker) forget(tk *task) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tasks[tk.ID()] == tk {
		tk.stop()
		delete(t.tasks, tk.ID())
	}
}
