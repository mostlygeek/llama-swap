package router

import (
	"net/http"
	"net/http/httptest"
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
	if lease.Active() || lease.Retain() {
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
	lease.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Body.String() != "ok:a" {
		t.Errorf("request through the lease: body=%q", w.Body.String())
	}

	if !lease.Retain() {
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
	if lease.Retain() || lease.Active() || a.holds.Load() != 0 {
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
