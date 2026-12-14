package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/modelmanager"
)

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
