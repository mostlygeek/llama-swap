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
	Cancelled
	// Unavailable means polling timed out without a confirmed outcome.
	Unavailable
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
	case Cancelled:
		return "cancelled"
	case Unavailable:
		return "unavailable"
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
	// EndedAt is when the tracker first learned the outcome.
	EndedAt time.Time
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
	// Apply client responses to this task even if its ID has since been reused.
	// Observe records a terminal status. Collected also releases the result wait.
	Observe(status Status)
	Collected()
	// Cancelled reports that the backend accepted a request to stop the task.
	Cancelled()
	// Remove forgets this task with the given terminal outcome.
	Remove(reason State)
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
	// Cancel stops the work unless the task is already known to have ended.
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
	polling        context.Context
	stopPolling    context.CancelFunc

	// cancelled is set when the backend accepts a cancellation request.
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

// Observe keeps the first terminal result. Only follow delivers callbacks,
// so a client response can stop polling without releasing the model.
func (tk *task) Observe(status Status) {
	tk.mu.Lock()
	defer tk.mu.Unlock()
	if !tk.status.State.Ended() && status.State.Ended() {
		status.EndedAt = time.Now()
		tk.status = status
		tk.stopPolling()
	}
}

func (tk *task) Cancel(ctx context.Context) error {
	// A polling timeout ends tracking, but the job may still be running.
	if state := tk.Status().State; state.Ended() && state != Unavailable {
		tk.closeCollected()
		return nil
	}
	stopped, err := tk.backend.Cancel(ctx)
	if err != nil {
		return err
	}
	if stopped {
		tk.Remove(Cancelled)
	} else {
		tk.Cancelled()
	}
	return nil
}

func (tk *task) Collected() {
	tk.Observe(Status{State: Completed, Progress: 100})
	tk.closeCollected()
}

func (tk *task) Remove(reason State) {
	tk.Observe(Status{State: reason, Progress: -1})
	tk.tracker.forget(tk)
}

// Cancelled keeps the task from waiting for its result to be collected: the
// work can complete before it gets to stop, and nobody wants that result.
func (tk *task) Cancelled() {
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
// called serially for changes and once for the terminal status, even when
// already finished at submission. Removing a task or closing the tracker
// does not imply completion. A task with an existing ID replaces it.
func (t *Tracker) Track(backend Backend, status Status, changed func(Status)) Task {
	ctx, stop := context.WithCancel(t.ctx)
	tk := &task{
		backend: backend,
		tracker: t,
		changed: changed,
		stop:    stop,
		done:    make(chan struct{}),
	}
	tk.closeDone = sync.OnceFunc(func() { close(tk.done) })
	tk.collected, tk.closeCollected = context.WithCancel(ctx)
	tk.polling, tk.stopPolling = context.WithCancel(ctx)
	if status.State.Ended() {
		tk.Observe(status)
	} else {
		tk.status = status
	}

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

	// Report the terminal status even if the job finished at submission,
	// collection beat the first poll, or the upstream stopped answering.
	t.pollUntilEnded(tk)
	status := tk.Status()
	if status.State.Ended() && tk.changed != nil {
		tk.changed(status)
	}
	tk.changed = nil
	state := status.State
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

// pollUntilEnded stops on a terminal observation or tracker shutdown.
func (t *Tracker) pollUntilEnded(tk *task) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	lastAnswer := time.Now()
	for {
		select {
		case <-tk.polling.Done():
			return
		case <-ticker.C:
		}
		pollCtx, cancel := context.WithTimeout(tk.polling, pollTimeout)
		status, err := tk.backend.Poll(pollCtx)
		cancel()
		if tk.polling.Err() != nil {
			return
		}
		if err == nil {
			lastAnswer = time.Now()
			if status.State.Ended() {
				tk.Observe(status)
				return
			}
			tk.mu.Lock()
			changed := !tk.status.State.Ended() && tk.status != status
			if changed {
				tk.status = status
			}
			tk.mu.Unlock()
			if changed && tk.changed != nil {
				tk.changed(status)
			}
			continue
		}
		t.logger.Debugf("async task %s: reading status: %v", tk.ID(), err)
		if time.Since(lastAnswer) >= maxPollFailure {
			t.logger.Warnf("async task %s: status unavailable for %v, no longer waiting for it: %v", tk.ID(), maxPollFailure, err)
			tk.Observe(Status{State: Unavailable, Progress: -1})
			return
		}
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
