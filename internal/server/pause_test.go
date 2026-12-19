package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// pauseServer posts to /api/models/pause and checks the response.
func pauseServer(t *testing.T, s *Server) {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/pause", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("pause status=%d body=%q", w.Code, w.Body.String())
	}
	var body map[string]bool
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || !body["paused"] {
		t.Fatalf("pause body=%q want {\"paused\":true}", w.Body.String())
	}
}

// assertPausedResponse checks w holds the 503 a paused server returns.
func assertPausedResponse(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503; body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), swaputil.ErrInferencePaused.Error()) {
		t.Errorf("body=%q want it to contain %q", w.Body.String(), swaputil.ErrInferencePaused.Error())
	}
}

func TestServer_PauseUnloadsModels(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	s := newTestServer(local, newStubRouter(nil, ""))

	got := make(chan swaputil.InferencePausedEvent, 1)
	cancel := event.On(func(e swaputil.InferencePausedEvent) { got <- e })
	defer cancel()

	pauseServer(t, s)

	if n := local.unloadCalls.Load(); n != 1 {
		t.Errorf("unloadCalls=%d want 1", n)
	}
	if len(local.unloadModels) != 0 {
		t.Errorf("unloadModels=%v want empty for unload all", local.unloadModels)
	}
	select {
	case e := <-got:
		if !e.Paused {
			t.Errorf("event=%+v want Paused=true", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pause event not received")
	}
}

func TestServer_PauseRejectsLocalInference(t *testing.T) {
	var served atomic.Int32
	local := newStubRouter([]string{"m1"}, "")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) { served.Add(1) }
	s := newTestServer(local, newStubRouter(nil, ""))

	pauseServer(t, s)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	assertPausedResponse(t, w)
	if n := served.Load(); n != 0 {
		t.Errorf("local router served %d requests while paused, want 0", n)
	}
}

func TestServer_PauseAllowsPeerInference(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"m1"}, ""),
		newStubRouter([]string{"peer-model"}, "peer response"),
	)

	pauseServer(t, s)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("peer-model"))
	if w.Code != http.StatusOK || w.Body.String() != "peer response" {
		t.Fatalf("status=%d body=%q want 200 peer response", w.Code, w.Body.String())
	}
}

func TestServer_PauseRejectsUpstream(t *testing.T) {
	s := newTestServerWithConfig(
		config.Config{Models: map[string]config.ModelConfig{"m1": {}}},
		newStubRouter([]string{"m1"}, "ok"),
		newStubRouter(nil, ""),
	)

	pauseServer(t, s)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/health", nil))
	assertPausedResponse(t, w)
}

func TestServer_PauseRejectsComfyUI(t *testing.T) {
	s := newTestServerWithConfig(
		config.Config{Models: map[string]config.ModelConfig{config.ComfyUIModelID: {}}},
		newStubRouter([]string{config.ComfyUIModelID}, "ok"),
		newStubRouter(nil, ""),
	)

	pauseServer(t, s)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/comfyui/prompt", strings.NewReader("{}")))
	assertPausedResponse(t, w)
}

func TestServer_ResumeAllowsInference(t *testing.T) {
	s := newTestServer(newStubRouter([]string{"m1"}, "local response"), newStubRouter(nil, ""))

	pauseServer(t, s)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/resume", nil))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"paused":false}` {
		t.Fatalf("resume status=%d body=%q", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	if w.Code != http.StatusOK || w.Body.String() != "local response" {
		t.Fatalf("status=%d body=%q want 200 local response", w.Code, w.Body.String())
	}
}

func TestServer_PauseSkipsPreload(t *testing.T) {
	var served atomic.Int32
	local := newStubRouter([]string{"m1"}, "ok")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) { served.Add(1) }
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Hooks: config.HooksConfig{
		OnStartup: config.HookOnStartup{Preload: []string{"m1"}},
	}}
	pauseServer(t, s)

	got := make(chan swaputil.ModelPreloadedEvent, 1)
	cancel := event.On(func(e swaputil.ModelPreloadedEvent) { got <- e })
	defer cancel()

	s.startPreload()

	select {
	case e := <-got:
		t.Fatalf("preload ran while paused: %+v", e)
	case <-time.After(200 * time.Millisecond):
	}
	if n := served.Load(); n != 0 {
		t.Errorf("local router served %d preload requests while paused, want 0", n)
	}
}

// TestServer_PauseAllowsConfiguredVoices checks voices answered from config are
// still listed for a locked model: that never starts it.
func TestServer_PauseAllowsConfiguredVoices(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"m1": {Capabilities: config.ModelCapConfig{Voices: []string{"v1"}}},
	}}
	s := newTestServerWithConfig(cfg, newStubRouter([]string{"m1"}, "ok"), newStubRouter(nil, ""))
	if w := modelPauseRequest(t, s, "pause", "m1"); w.Code != http.StatusOK {
		t.Fatalf("pause status=%d body=%q", w.Code, w.Body.String())
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/audio/voices?model=m1", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "v1") {
		t.Fatalf("voices status=%d want 200; body=%q", w.Code, w.Body.String())
	}
}

// TestServer_PauseSurvivesReload checks that a replacement Server built while
// the old one is still serving shares its pause state, so a pause that lands
// after the replacement was built still rejects requests on the new server.
func TestServer_PauseSurvivesReload(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  m1:
    cmd: echo ready
    proxy: http://localhost:8080
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	locks, err := lock.New(context.Background(), st.KeyValue())
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}

	first, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, locks)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer first.Shutdown(time.Second)

	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, locks)
	if err != nil {
		t.Fatalf("New after pause: %v", err)
	}
	defer s.Shutdown(time.Second)

	pauseServer(t, first)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	assertPausedResponse(t, w)
}

// TestServer_PauseRejectsOversizedBody checks the pause API caps its body like
// the model routes do.
func TestServer_PauseRejectsOversizedBody(t *testing.T) {
	s := newTestServerWithConfig(
		config.Config{MaxRequestBodyMB: 1, Models: map[string]config.ModelConfig{"m1": {}}},
		newStubRouter([]string{"m1"}, "ok"),
		newStubRouter(nil, ""),
	)
	body := `{"model":"` + strings.Repeat("a", 1<<20) + `"}`
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/models/pause", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status=%d want 413; body=%q", w.Code, w.Body.String())
	}
}

// TestServer_PauseChecksProfileTarget checks locking is applied to the
// model the active profile resolves to, not the requested name it replaces.
func TestServer_PauseChecksProfileTarget(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  real:
    cmd: echo ready
    proxy: http://localhost:8080
  hidden:
    cmd: echo hidden
    proxy: http://localhost:8081
profiles:
  p:
    pins:
      real: hidden
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	s := newTestServerWithConfig(cfg, newStubRouter([]string{"real", "hidden"}, "ok"), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/profiles/active", strings.NewReader(`{"name":"p"}`))
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("activate profile status=%d body=%q", w.Code, w.Body.String())
	}

	if w := modelPauseRequest(t, s, "pause", "real"); w.Code != http.StatusOK {
		t.Fatalf("pause real status=%d body=%q", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("real"))
	if w.Code != http.StatusOK {
		t.Fatalf("pinned unlocked target status=%d want 200; body=%q", w.Code, w.Body.String())
	}

	if w := modelPauseRequest(t, s, "pause", "hidden"); w.Code != http.StatusOK {
		t.Fatalf("pause hidden status=%d body=%q", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("real"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("pinned locked target status=%d want 503; body=%q", w.Code, w.Body.String())
	}
}

// TestServer_PauseGatesRouterStarts covers a request that passed the lock
// checks just before a pause: it reaches the router after the unload, and the
// router's start gate must keep the model from starting.
func TestServer_PauseGatesRouterStarts(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  m1:
    cmd: echo ready
    proxy: http://localhost:8080
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()

	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Shutdown(time.Second)

	pauseServer(t, s)

	// Skip serveLocal, as a request already past its check would.
	w := httptest.NewRecorder()
	s.local.ServeHTTP(w, chatRequest("m1"))
	assertPausedResponse(t, w)
	if running := s.local.RunningModels(); len(running) != 0 {
		t.Errorf("RunningModels()=%v want none while paused", running)
	}
}

// TestServer_ResumeWaitsForPauseUnload checks that a resume sent while a pause
// is still unloading waits for the unload, so no model a request starts after
// the resume is stopped by it.
func TestServer_ResumeWaitsForPauseUnload(t *testing.T) {
	unloading := make(chan struct{})
	release := make(chan struct{})
	local := newStubRouter([]string{"m1"}, "")
	local.onUnload = func() {
		close(unloading)
		<-release
	}
	s := newTestServer(local, newStubRouter(nil, ""))

	paused := make(chan struct{})
	go func() {
		defer close(paused)
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/models/pause", nil))
	}()
	<-unloading

	resumed := make(chan struct{})
	go func() {
		defer close(resumed)
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/models/resume", nil))
	}()
	select {
	case <-resumed:
		t.Fatal("resume returned while the pause was still unloading")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	for _, done := range []chan struct{}{paused, resumed} {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("pause or resume did not return after the unload finished")
		}
	}
	if s.locks.Snapshot().Paused {
		t.Error("still paused after resume")
	}
}
