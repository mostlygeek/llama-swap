package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newModelPauseTestServer(t *testing.T) (*Server, *stubRouter) {
	t.Helper()
	local := newStubRouter([]string{"m1", "m2"}, "ok")
	cfg := config.Config{Models: map[string]config.ModelConfig{"m1": {}, "m2": {}}}
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
	t.Cleanup(func() { _ = s.store.Close() })
	return s, local
}

func modelPauseRequest(t *testing.T, s *Server, action, model string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/models/"+action, strings.NewReader(`{"model":"`+model+`"}`))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(w, req)
	return w
}

func TestServer_PauseModelRejectsOnlyTarget(t *testing.T) {
	s, local := newModelPauseTestServer(t)
	w := modelPauseRequest(t, s, "pause", "m1")
	if w.Code != http.StatusOK {
		t.Fatalf("pause status=%d body=%q", w.Code, w.Body.String())
	}
	assert.Error(t, s.locks.Check("m1"))
	assert.NoError(t, s.locks.Check("m2"))
	if len(local.unloadModels) != 1 || local.unloadModels[0] != "m1" {
		t.Fatalf("unload models = %v, want [m1]", local.unloadModels)
	}

	for _, tc := range []struct {
		model  string
		status int
	}{{"m1", http.StatusServiceUnavailable}, {"m2", http.StatusOK}} {
		w = httptest.NewRecorder()
		s.ServeHTTP(w, chatRequest(tc.model))
		if w.Code != tc.status {
			t.Errorf("%s status=%d want %d; body=%q", tc.model, w.Code, tc.status, w.Body.String())
		}
	}

	w = modelPauseRequest(t, s, "resume", "m1")
	if w.Code != http.StatusOK {
		t.Fatalf("resume status=%d body=%q", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	if w.Code != http.StatusOK {
		t.Fatalf("resumed model status=%d body=%q", w.Code, w.Body.String())
	}
}

const pauseNamesConfig = `
models:
  m1:
    cmd: echo ready
    proxy: http://localhost:8080
    aliases: [nick]
  other:
    cmd: echo ready
    proxy: http://localhost:8081
selectors:
  sel:
    strategy: pin
    targets: [m1]
profiles:
  p:
    pins:
      pinned: m1
`

// TestServer_PauseAppliesToEveryName checks a lock set through an alias holds
// for every name that resolves to the model, and that a client without a grant
// for the model gets the same 403 as when it is not locked.
func TestServer_PauseAppliesToEveryName(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(pauseNamesConfig))
	require.NoError(t, err)

	get := func(path string) *http.Request { return httptest.NewRequest(http.MethodGet, path, nil) }
	requests := map[string]func() *http.Request{
		"model":    func() *http.Request { return chatRequest("m1") },
		"alias":    func() *http.Request { return chatRequest("nick") },
		"selector": func() *http.Request { return chatRequest("sel") },
		"profile":  func() *http.Request { return chatRequest("pinned") },
		"upstream": func() *http.Request { return get("/upstream/nick/health") },
		"props":    func() *http.Request { return get("/props?model=nick") },
	}
	for _, tc := range []struct {
		name   string
		grants []grant.Grant
		want   int
	}{
		{"granted", grant.FullAccess, http.StatusServiceUnavailable},
		{"not granted", []grant.Grant{grant.Inference, grant.Upstream, grant.Operator, grant.Model("other")}, http.StatusForbidden},
	} {
		s := grantServer(t, cfg, newStubRouter([]string{"m1", "other"}, "ok"), tc.grants...)
		_, err := s.setActiveProfile("p")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, modelPauseRequest(t, s, "pause", "nick").Code)
		for name, request := range requests {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, request())
				assert.Equal(t, tc.want, w.Code, w.Body.String())
			})
		}
	}
}

// TestServer_PauseRefusesUnclearTarget checks a request that fails to name a
// model is refused rather than read as a pause of every model.
func TestServer_PauseRefusesUnclearTarget(t *testing.T) {
	for _, tc := range []struct {
		query, body string
		want        int
	}{
		{"", `{"modle":"m1"}`, http.StatusBadRequest},
		{"", `{"model":" "}`, http.StatusBadRequest},
		{"", `{"model":null}`, http.StatusBadRequest},
		{"", `{"model":7}`, http.StatusBadRequest},
		{"", `null`, http.StatusBadRequest},
		{"?model=m1", `{"model":null}`, http.StatusBadRequest},
		{"", `{"model":"missing"}`, http.StatusNotFound},
		{"?model=", "", http.StatusBadRequest},
	} {
		s, local := newModelPauseTestServer(t)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/pause"+tc.query, strings.NewReader(tc.body)))
		assert.Equal(t, tc.want, w.Code, "%s %s", tc.query, tc.body)
		assert.NoError(t, s.locks.Check("m1"))
		assert.Zero(t, local.unloadCalls.Load())
	}
}

// TestServer_UnreadableLocksRefuseRequests checks a store failure refuses the
// request without telling the client about the store.
func TestServer_UnreadableLocksRefuseRequests(t *testing.T) {
	s, _ := newModelPauseTestServer(t)
	require.NoError(t, s.store.Close())
	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "inference locks could not be read")
	assert.NotContains(t, w.Body.String(), "sql")
}
