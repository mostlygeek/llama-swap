package router

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func leaseRequest(t *testing.T, model string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	return r.WithContext(swaputil.SetContext(t.Context(), swaputil.ReqContextData{
		Model: model, ModelID: model, Metadata: map[string]string{},
	}))
}

// serveAsync serves a request for model and returns a channel with its status.
func serveAsync(t *testing.T, b *baseRouter, model string) <-chan int {
	code := make(chan int, 1)
	r := leaseRequest(t, model)
	go func() {
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		code <- w.Code
	}()
	return code
}

func TestBaseRouter_LeaseBlocksSwap(t *testing.T) {
	a, other := newFakeProcess("a"), newFakeProcess("b")
	a.markReady()
	other.autoReady = true
	b := newTestBase(t, map[string]process.Process{"a": a, "b": other},
		&stubPlanner{evict: map[string][]string{"b": {"a"}}})

	r, lease := WithLease(leaseRequest(t, "a"))
	if lease.Active() || lease.retain() {
		t.Fatal("lease began before its request was served")
	}
	b.ServeHTTP(httptest.NewRecorder(), r)
	if !lease.Active() || a.holds.Load() != 1 {
		t.Fatalf("after serving: active=%v process holds=%d", lease.Active(), a.holds.Load())
	}

	swapped := serveAsync(t, b, "b")
	blocked := func(when string) {
		t.Helper()
		select {
		case <-swapped:
			t.Fatalf("swapped %s", when)
		case <-time.After(50 * time.Millisecond):
		}
	}
	blocked("while leased")

	w := httptest.NewRecorder()
	if !lease.Serve(w, httptest.NewRequest(http.MethodGet, "/", nil)) || w.Body.String() != "ok:a" {
		t.Errorf("request through the lease: body=%q", w.Body.String())
	}

	if !lease.retain() {
		t.Fatal("could not retain a current lease")
	}
	lease.Release()
	blocked("while retained")
	lease.Release()
	select {
	case code := <-swapped:
		if code != http.StatusOK {
			t.Errorf("status=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not swap after the lease ended")
	}

	lease.Release()
	if lease.retain() || lease.Active() || a.holds.Load() != 0 {
		t.Errorf("ended lease: active=%v process holds=%d", lease.Active(), a.holds.Load())
	}
}

func TestBaseRouter_LeaseKeepsConcurrencySlot(t *testing.T) {
	a := newFakeProcess("a")
	a.markReady()
	b := newTestBaseWithConfig(t, config.Config{
		HealthCheckTimeout: 5,
		Models:             map[string]config.ModelConfig{"a": {ConcurrencyLimit: 1}},
	}, map[string]process.Process{"a": a}, &stubPlanner{})

	r, lease := WithLease(leaseRequest(t, "a"))
	b.ServeHTTP(httptest.NewRecorder(), r)
	if code := <-serveAsync(t, b, "a"); code != http.StatusTooManyRequests {
		t.Errorf("status=%d while leased, want 429", code)
	}
	lease.Release()
	if code := <-serveAsync(t, b, "a"); code != http.StatusOK {
		t.Errorf("status=%d after release, want 200", code)
	}
}

func TestBaseRouter_LeaseEndsWithItsProcess(t *testing.T) {
	a := newFakeProcess("a")
	a.markReady()
	b := newTestBase(t, map[string]process.Process{"a": a}, &stubPlanner{})

	r, lease := WithLease(leaseRequest(t, "a"))
	b.ServeHTTP(httptest.NewRecorder(), r)
	b.Unload(0, "a")
	if lease.Active() {
		t.Error("active after its process stopped")
	}
	a.markReady()
	if lease.Active() {
		t.Error("active after the model restarted")
	}
	lease.Release()
}

func TestBaseRouter_LeaseNotGranted(t *testing.T) {
	b := newTestBase(t, map[string]process.Process{}, &stubPlanner{})
	r, lease := WithLease(leaseRequest(t, "nope"))
	b.ServeHTTP(httptest.NewRecorder(), r)
	if lease.Active() {
		t.Error("active without having been served")
	}
	lease.Release()
}

// lateRequest starts a request through a lease of model a that already ended.
// It blocks in the process until the returned function is called.
func lateRequest(t *testing.T, b *baseRouter, a *fakeProcess) (lease *Lease, served <-chan bool, finish func()) {
	r, lease := WithLease(leaseRequest(t, "a"))
	b.ServeHTTP(httptest.NewRecorder(), r)
	lease.Release()

	started, release := make(chan struct{}), make(chan struct{})
	finish = sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	result := make(chan bool, 1)
	go func() {
		result <- lease.Serve(blockingWriter{httptest.NewRecorder(), started, release}, httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	<-started
	return lease, result, finish
}

// blockingWriter holds up the response like a slow client.
type blockingWriter struct {
	*httptest.ResponseRecorder
	started, release chan struct{}
}

func (w blockingWriter) Write(b []byte) (int, error) {
	close(w.started)
	<-w.release
	return w.ResponseRecorder.Write(b)
}

func TestBaseRouter_LeaseLateRequestDelaysSwap(t *testing.T) {
	a, other := newFakeProcess("a"), newFakeProcess("b")
	a.markReady()
	other.autoReady = true
	b := newTestBase(t, map[string]process.Process{"a": a, "b": other},
		&stubPlanner{evict: map[string][]string{"b": {"a"}}})
	lease, served, finish := lateRequest(t, b, a)

	swapped := serveAsync(t, b, "b")
	refused := func() bool {
		return !lease.Serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}
	for deadline := time.Now().Add(5 * time.Second); !refused(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a waiting swap did not stop new requests")
		}
	}
	select {
	case <-swapped:
		t.Fatal("swapped during a late request")
	case <-time.After(50 * time.Millisecond):
	}
	if a.State() != process.StateReady {
		t.Fatalf("state=%s during a late request", a.State())
	}

	finish()
	if !<-served {
		t.Error("late request was not served")
	}
	select {
	case code := <-swapped:
		if code != http.StatusOK {
			t.Errorf("status=%d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not swap after the late request")
	}
	if !refused() {
		t.Error("served by a stopped process")
	}
}

func TestBaseRouter_LeaseLateRequestDoesNotDelayUnload(t *testing.T) {
	for _, target := range []string{"a", "b"} {
		t.Run(target, func(t *testing.T) {
			a, other := newFakeProcess("a"), newFakeProcess("b")
			a.markReady()
			other.autoReady = true
			b := newTestBase(t, map[string]process.Process{"a": a, "b": other},
				&stubPlanner{evict: map[string][]string{"b": {"a"}}})
			lateRequest(t, b, a)
			serveAsync(t, b, "b")
			for !b.lateRequests("a").isClosed() {
				time.Sleep(time.Millisecond)
			}

			unloaded := make(chan struct{})
			go func() { b.Unload(time.Second, target); close(unloaded) }()
			select {
			case <-unloaded:
			case <-time.After(5 * time.Second):
				t.Fatal("unload waited for the late request")
			}
		})
	}
}

func (l *lateRequests) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func TestBaseRouter_UnloadReleasesLateDownload(t *testing.T) {
	testLateDownloadAfterStop(t, func(b *baseRouter, _ *fakeProcess) { b.Unload(time.Second, "a") })
}

func TestBaseRouter_ExitReleasesLateDownload(t *testing.T) {
	testLateDownloadAfterStop(t, func(_ *baseRouter, a *fakeProcess) { a.setState(process.StateStopped) })
}

func testLateDownloadAfterStop(t *testing.T, stop func(*baseRouter, *fakeProcess)) {
	t.Helper()
	for _, name := range []string{"waiting swap", "replacement process"} {
		t.Run(name, func(t *testing.T) {
			a, other := newFakeProcess("a"), newFakeProcess("b")
			a.markReady()
			other.autoReady = true
			b := newTestBase(t, map[string]process.Process{"a": a, "b": other},
				&stubPlanner{evict: map[string][]string{"b": {"a"}}})
			_, served, finish := lateRequest(t, b, a)
			defer finish()
			if name == "replacement process" {
				stop(b, a)
				a.markReady()
			}
			swapped := serveAsync(t, b, "b")
			if name == "waiting swap" {
				for deadline := time.Now().Add(time.Second); !b.lateRequests("a").isClosed(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("swap did not start draining")
					}
				}
				stop(b, a)
			}
			select {
			case code := <-swapped:
				if code != http.StatusOK {
					t.Fatalf("status=%d", code)
				}
			case <-time.After(time.Second):
				t.Fatal("swap still waiting for a stopped process's client")
			}
			finish()
			if !<-served {
				t.Error("original request was not served")
			}
		})
	}
}
