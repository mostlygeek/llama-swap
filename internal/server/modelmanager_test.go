package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/modelmanager"
	"github.com/mostlygeek/llama-swap/internal/process"
)

type idleAwareStub struct {
	*stubRouter
	blockers []string
}

func (s *idleAwareStub) UnloadModelsIfIdle(_ context.Context, targets []string) ([]string, error) {
	if len(s.blockers) > 0 {
		return s.blockers, nil
	}
	s.Unload(0, targets...)
	return nil, nil
}

func TestServer_UnloadModelsWhenIdleNeverCutsActiveRequests(t *testing.T) {
	rt := &idleAwareStub{stubRouter: &stubRouter{running: map[string]process.ProcessState{"a": process.StateReady}}}
	rt.onUnload = func() { rt.running = map[string]process.ProcessState{} }
	s := newTestServer(rt, &stubRouter{})
	s.inflight = newInflightTracker()
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	id := s.inflight.Add(request, func() {})
	s.inflight.mu.Lock()
	s.inflight.requests[id].entry.Model = "a"
	s.inflight.mu.Unlock()
	rt.blockers = []string{"a"}
	if err := s.UnloadModelsWhenIdle([]string{"a"}); err == nil || rt.unloadCalls.Load() != 0 {
		t.Fatalf("active request was not protected: err=%v unloads=%d", err, rt.unloadCalls.Load())
	}
	s.inflight.Remove(id)
	rt.blockers = nil
	if err := s.UnloadModelsWhenIdle([]string{"a"}); err != nil {
		t.Fatal(err)
	}
	if len(rt.running) != 0 || rt.unloadCalls.Load() != 1 {
		t.Fatalf("models did not unload: running=%v calls=%d", rt.running, rt.unloadCalls.Load())
	}
	rt.running["a"] = process.StateReady
	other := s.inflight.Add(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), func() {})
	s.inflight.mu.Lock()
	s.inflight.requests[other].entry.Model = "other"
	s.inflight.mu.Unlock()
	if err := s.UnloadModelsWhenIdle([]string{"a"}); err != nil {
		t.Fatalf("request to another model blocked targeted unload: %v", err)
	}
	s.inflight.Remove(other)
}

func TestServer_ModelManagerRoute(t *testing.T) {
	s := newTestServer(&stubRouter{}, &stubRouter{})

	req := httptest.NewRequest(http.MethodGet, "/api/manager/status", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("without manager: %d", w.Code)
	}

	// Attached but not configured: closed.
	m := modelmanager.New("", "", nil)
	m.Attach(config.Config{}, s)
	s.SetModelManager(m)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/manager/status", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("unconfigured manager: %d", w.Code)
	}
}

func TestServer_ModelManagerBehindGlobalAPIKeys(t *testing.T) {
	s := newTestServerWithConfig(config.Config{RequiredAPIKeys: []string{"global"}}, &stubRouter{}, &stubRouter{})
	m := modelmanager.New("", "", nil)
	m.Attach(config.Config{ModelManager: config.ModelManagerConfig{Enabled: true, APIKeys: []string{"mgr"}}}, s)
	s.SetModelManager(m)

	req := httptest.NewRequest(http.MethodGet, "/api/manager/status", nil)
	req.Header.Set("X-Manager-Key", "mgr")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("manager key alone must not pass global apiKeys: %d", w.Code)
	}
	req.Header.Set("Authorization", "Bearer global")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("both keys: %d %s", w.Code, w.Body)
	}
}
