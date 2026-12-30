package async

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

type nopLogger struct{}

func (nopLogger) Debugf(string, ...any) {}
func (nopLogger) Infof(string, ...any)  {}
func (nopLogger) Warnf(string, ...any)  {}

// fakeBackend is a Backend that reports whatever state and err hold when polled.
type fakeBackend struct {
	id    string
	wait  time.Duration
	state atomic.Int32
	err   atomic.Pointer[error]
	polls atomic.Int32
	// hang makes polls wait for their context.
	hang atomic.Bool

	cancels   atomic.Int32
	cancelErr error
	// slowCancel makes the work go on after a cancel.
	slowCancel bool
}

func (j *fakeBackend) ID() string          { return j.id }
func (j *fakeBackend) Model() string       { return "m" }
func (j *fakeBackend) Wait() time.Duration { return j.wait }
func (j *fakeBackend) Poll(ctx context.Context) (Status, error) {
	j.polls.Add(1)
	if j.hang.Load() {
		<-ctx.Done()
		return Status{}, ctx.Err()
	}
	if err := j.err.Load(); err != nil {
		return Status{}, *err
	}
	return Status{State: State(j.state.Load())}, nil
}
func (j *fakeBackend) Cancel(context.Context) (bool, error) {
	j.cancels.Add(1)
	return !j.slowCancel, j.cancelErr
}
func (j *fakeBackend) set(s State) { j.state.Store(int32(s)) }

// isDone reports whether j's Done channel is closed.
func isDone(j Task) bool {
	select {
	case <-j.Done():
		return true
	default:
		return false
	}
}

// testTracker runs fn with a fake clock and a tracker following backend.
func testTracker(t *testing.T, backend *fakeBackend, fn func(tr *Tracker, j Task)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		tr := NewTracker(nopLogger{})
		j := tr.Track(backend, Status{}, nil)
		fn(tr, j)
		tr.Close()
		assert.True(t, isDone(j), "closing ends every task")
	})
}

func pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestAsync_NotDoneWhileRunning(t *testing.T) {
	backend := &fakeBackend{id: "a"}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		pass(3 * time.Hour)
		assert.False(t, isDone(j))
		assert.Greater(t, backend.polls.Load(), int32(100))
	})
}

func TestAsync_CompletedWaitsForCollection(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Minute}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(30 * time.Second)
		assert.False(t, isDone(j))
		j.Collected()
		synctest.Wait()
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.True(t, ok, "a finished task can still be looked up")
		j.Collected()
	})
}

func TestAsync_CompletedWaitExpires(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Minute}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(pollInterval + 59*time.Second)
		assert.False(t, isDone(j))
		pass(2 * time.Second)
		assert.True(t, isDone(j))

		polls := backend.polls.Load()
		pass(retention - time.Hour)
		assert.Equal(t, polls, backend.polls.Load(), "a finished task is not polled")
		_, ok := tr.Lookup("a")
		assert.True(t, ok)
		pass(2 * time.Hour)
		_, ok = tr.Lookup("a")
		assert.False(t, ok, "finished tasks are forgotten")
	})
}

func TestAsync_CompletedZeroWaitHasNoLimit(t *testing.T) {
	backend := &fakeBackend{id: "a"}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(24 * time.Hour)
		assert.False(t, isDone(j))
		j.Collected()
		synctest.Wait()
		assert.True(t, isDone(j))
	})
}

func TestAsync_CompletedEndsWhenResultIsGone(t *testing.T) {
	backend := &fakeBackend{id: "a"}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(time.Hour)
		err := errors.New("busy")
		backend.err.Store(&err)
		pass(time.Hour)
		assert.False(t, isDone(j), "errors do not end the wait")

		backend.err.Store(nil)
		backend.set(Gone)
		pass(pollInterval)
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.False(t, ok)
	})
}

func TestAsync_CollectedBeforePollSeesIt(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		j.Collected()
		synctest.Wait()
		assert.True(t, isDone(j))
	})
}

func TestAsync_SlowPollDoesNotDelayDone(t *testing.T) {
	for _, completed := range []bool{false, true} {
		backend := &fakeBackend{id: "a", wait: time.Minute}
		testTracker(t, backend, func(tr *Tracker, j Task) {
			if completed {
				backend.set(Completed)
				pass(pollInterval)
			}
			backend.hang.Store(true)
			pass(pollInterval + time.Second)
			assert.False(t, isDone(j))
			j.Collected()
			synctest.Wait()
			assert.True(t, isDone(j), "collected during a poll, completed=%v", completed)
			_, ok := tr.Lookup("a")
			assert.True(t, ok)
		})
	}
	backend := &fakeBackend{id: "a", wait: 3 * time.Second}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(pollInterval)
		backend.hang.Store(true)
		pass(3*time.Second + time.Millisecond)
		assert.True(t, isDone(j), "expired during a poll")
	})
}

func TestAsync_FailedDoesNotWait(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Failed)
		pass(pollInterval)
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.True(t, ok, "the client can still read why it failed")
	})
}

func TestAsync_GoneIsForgotten(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Gone)
		pass(pollInterval)
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.False(t, ok)
	})
}

func TestAsync_Remove(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		j.Remove(Gone)
		synctest.Wait()
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.False(t, ok)
	})
}

func TestAsync_PollErrors(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		err := errors.New("busy")
		backend.err.Store(&err)
		pass(maxPollFailure - time.Minute)
		backend.err.Store(nil)
		pass(pollInterval)
		backend.err.Store(&err)
		pass(maxPollFailure - time.Minute)
		assert.False(t, isDone(j), "an answer restarts the limit")
		pass(2 * time.Minute)
		assert.Equal(t, Unavailable, j.Status().State)
		assert.True(t, isDone(j))

		// A cancel request can still hold the task when polling gives up.
		backend.cancelErr = errors.New("refused")
		assert.ErrorIs(t, j.Cancel(t.Context()), backend.cancelErr)
		assert.EqualValues(t, 1, backend.cancels.Load())
		assert.Equal(t, Unavailable, j.Status().State)
	})
}

func TestAsync_SameIDReplaces(t *testing.T) {
	first := &fakeBackend{id: "a"}
	testTracker(t, first, func(tr *Tracker, j Task) {
		second := &fakeBackend{id: "a"}
		replacement := tr.Track(second, Status{}, nil)
		synctest.Wait()
		assert.True(t, isDone(j))
		assert.False(t, isDone(replacement))
		got, ok := tr.Lookup("a")
		assert.True(t, ok)
		assert.Same(t, replacement, got)
	})
}

func TestAsync_TrackAfterClose(t *testing.T) {
	tr := NewTracker(nopLogger{})
	tr.Close()
	assert.True(t, isDone(tr.Track(&fakeBackend{id: "a"}, Status{}, nil)))
	_, ok := tr.Lookup("a")
	assert.False(t, ok)
}

func TestAsync_Cancel(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour, cancelErr: errors.New("refused")}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		assert.Error(t, j.Cancel(t.Context()))
		synctest.Wait()
		assert.False(t, isDone(j), "a task that could not be cancelled is still running")

		backend.cancelErr = nil
		assert.NoError(t, j.Cancel(t.Context()))
		synctest.Wait()
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.False(t, ok)
	})
}

func TestAsync_CancelFollowsUntilStopped(t *testing.T) {
	b := &fakeBackend{id: "a", slowCancel: true}
	b.set(Running)
	testTracker(t, b, func(tr *Tracker, j Task) {
		assert.NoError(t, j.Cancel(t.Context()))
		pass(10 * time.Second)
		assert.False(t, isDone(j), "the model is busy until the work stopped")
		b.set(Failed)
		pass(pollInterval)
		assert.True(t, isDone(j))
		_, ok := tr.Lookup("a")
		assert.True(t, ok, "clients can still read that it was cancelled")
	})
}

func TestAsync_CancelledTaskThatCompletes(t *testing.T) {
	b := &fakeBackend{id: "a", slowCancel: true}
	b.set(Running)
	testTracker(t, b, func(tr *Tracker, j Task) {
		pass(pollInterval)
		b.set(Completed) // before the tracker noticed
		assert.NoError(t, j.Cancel(t.Context()))
		pass(pollInterval)
		assert.True(t, isDone(j), "nobody waits for the result of a cancelled task")
	})
}

func TestAsync_CancelCompletedKeepsResult(t *testing.T) {
	backend := &fakeBackend{id: "a", wait: time.Hour}
	testTracker(t, backend, func(tr *Tracker, j Task) {
		backend.set(Completed)
		pass(pollInterval)
		assert.False(t, isDone(j))
		assert.NoError(t, j.Cancel(t.Context()))
		synctest.Wait()
		assert.True(t, isDone(j))
		assert.Zero(t, backend.cancels.Load())
		_, ok := tr.Lookup("a")
		assert.True(t, ok)
	})
}

func TestAsync_TerminalStatusWithoutPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewTracker(nopLogger{})
		var got []State
		track := func(id string, state State) Task {
			return tr.Track(&fakeBackend{id: id}, Status{State: state}, func(s Status) { got = append(got, s.State) })
		}
		finished := track("finished", Completed)
		synctest.Wait()
		finished.Collected()
		synctest.Wait()
		assert.Equal(t, []State{Completed}, got)
		assert.NoError(t, track("cancel", Running).Cancel(t.Context()))
		synctest.Wait()
		track("shutdown", Running)
		tr.Close()
		assert.Equal(t, []State{Completed, Cancelled}, got)
	})
}

func TestAsync_ShutdownPreservesKnownOutcomes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewTracker(nopLogger{})
		var results atomic.Int32
		record := func(s Status) {
			if s.State == Completed {
				results.Add(1)
			}
		}
		tr.Track(&fakeBackend{id: "initial"}, Status{State: Completed}, record)
		tr.Track(&fakeBackend{id: "fast"}, Status{}, record).Collected()
		tr.Close()
		assert.EqualValues(t, 2, results.Load())
	})
}

func TestAsync_ObservedCompletionStillWaitsForCollection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := NewTracker(nopLogger{})
		defer tr.Close()
		var got []Status
		j := tr.Track(&fakeBackend{id: "a"}, Status{}, func(s Status) { got = append(got, s) })
		when := time.Now()
		j.Observe(Status{State: Completed})
		pass(time.Minute)
		assert.False(t, isDone(j))
		j.Collected()
		synctest.Wait()
		assert.True(t, isDone(j))
		if assert.Len(t, got, 1) {
			assert.Equal(t, when, got[0].EndedAt)
		}
	})
}

func TestAsync_ChangedReportsNewStatusOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got []State
		tr := NewTracker(nopLogger{})
		backend := &fakeBackend{id: "a"}
		tr.Track(backend, Status{}, func(s Status) { got = append(got, s.State) })
		pass(3 * pollInterval)
		backend.set(Running)
		pass(3 * pollInterval)
		backend.set(Completed)
		pass(pollInterval)
		assert.Equal(t, []State{Running, Completed}, got)
		tr.Close()
	})
}
