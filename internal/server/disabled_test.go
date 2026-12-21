package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// disabledTestConfig has one enabled and one disabled model (the disabled one
// also carries an alias, so alias resolution must not leak it back in).
func disabledTestConfig(t *testing.T) config.Config {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  enabled-model:
    cmd: serve --port ${PORT}
    proxy: http://127.0.0.1:1
  disabled-model:
    cmd: serve --port ${PORT}
    proxy: http://127.0.0.1:2
    disabled: true
    aliases: [disabled-alias]
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	return cfg
}

func newDisabledTestServer(t *testing.T) (*Server, *stubRouter) {
	t.Helper()
	local := newStubRouter([]string{"enabled-model", "disabled-model"}, "served")
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = disabledTestConfig(t)
	return s, local
}

// TestServer_DisabledModel_Listings pins the listing behavior: /v1/models and
// the ollama-style listing exclude a disabled model entirely, while
// /api/models keeps it visible with disabled:true and state "disabled".
func TestServer_DisabledModel_Listings(t *testing.T) {
	s, _ := newDisabledTestServer(t)

	t.Run("/v1/models excludes disabled", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if strings.Contains(w.Body.String(), "disabled-model") || strings.Contains(w.Body.String(), "disabled-alias") {
			t.Errorf("/v1/models leaked the disabled model or its alias:\n%s", w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "enabled-model") {
			t.Errorf("/v1/models lost the enabled model:\n%s", w.Body.String())
		}
	})

	t.Run("modelStatus shows disabled flag and state", func(t *testing.T) {
		models := s.modelStatus()
		var seen bool
		for _, m := range models {
			if m.Id == "disabled-model" {
				seen = true
				if !m.Disabled {
					t.Errorf("disabled-model disabled flag = false, want true")
				}
				if m.State != "disabled" {
					t.Errorf("disabled-model state = %q, want \"disabled\"", m.State)
				}
			}
		}
		if !seen {
			t.Errorf("disabled-model missing from modelStatus()")
		}
	})
}

// TestServer_DisabledModel_UnloadRefused pins that the management unload
// endpoint refuses a disabled model (by ID or alias) with 403.
func TestServer_DisabledModel_UnloadRefused(t *testing.T) {
	s, local := newDisabledTestServer(t)

	for _, name := range []string{"disabled-model", "disabled-alias"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/models/unload/"+name, nil)
		s.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Errorf("unload %s: status = %d, want 403 body=%s", name, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "model is disabled") {
			t.Errorf("unload %s: body = %q, want the disabled message", name, w.Body.String())
		}
	}
	if local.unloadCalls.Load() != 0 {
		t.Errorf("unload calls = %d, want 0", local.unloadCalls.Load())
	}
}

// TestServer_DisabledModel_PreloadSkipped pins that a disabled model named in
// hooks.on_startup.preload is skipped without a ModelPreloadedEvent.
func TestServer_DisabledModel_PreloadSkipped(t *testing.T) {
	local := newStubRouter([]string{"enabled-model", "disabled-model"}, "ok")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		if data, ok := swaputil.ReadContext(r.Context()); ok && data.ModelID == "enabled-model" {
			local.running = map[string]process.ProcessState{"enabled-model": process.StateReady}
		}
		w.WriteHeader(http.StatusOK)
	}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = disabledTestConfig(t)
	s.cfg.Hooks = config.HooksConfig{
		OnStartup: config.HookOnStartup{Preload: []string{"enabled-model", "disabled-model"}},
	}

	got := make(chan swaputil.ModelPreloadedEvent, 2)
	cancel := event.On(func(e swaputil.ModelPreloadedEvent) { got <- e })
	defer cancel()

	s.StartPreload()

	select {
	case e := <-got:
		if e.ModelName != "enabled-model" || !e.Success {
			t.Fatalf("event=%+v want success for enabled-model", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("preload event not received for enabled-model")
	}

	select {
	case e := <-got:
		t.Fatalf("unexpected preload event for disabled model: %+v", e)
	case <-time.After(200 * time.Millisecond):
	}
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
