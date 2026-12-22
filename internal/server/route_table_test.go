package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestServer_RouteAccess pins which grant each route needs. A new route must
// be added here, which makes choosing its grant part of reviewing it.
func TestServer_RouteAccess(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	t.Cleanup(func() { s.store.Close() })

	const (
		public    = ""
		inference = "inference"
		upstream  = "upstream"
		operator  = "operator"
	)
	want := map[string]string{
		"GET /v1/models": inference,
		"GET /models":    inference,

		"GET /health":     public,
		"GET /wol-health": public,
		"GET /{$}":        public,
		// "/ui" is fork-omitted: only "GET /ui/" is registered (the index
		// redirect is handled by the SPA catch-all instead).
		"GET /ui/":         public,
		"GET /favicon.ico": public,
		"GET /upstream":    public,

		"/upstream/{upstreamPath...}": upstream,
		"/comfyui":                    upstream,
		"/comfyui/{comfyPath...}":     upstream,
		"/audiocpp":                   upstream,
		"/audiocpp/{audioCppPath...}": upstream,

		"/api/ui/session":                    operator,
		"GET /logs":                          operator,
		"GET /logs/stream":                   operator,
		"GET /logs/stream/{logMonitorID...}": operator,
		"GET /metrics":                       operator,
		"GET /unload":                        operator,
		"GET /running":                       operator,
		"POST /api/models/unload":            operator,
		"POST /api/models/unload/{model...}": operator,
		"POST /api/models/pause":             operator,
		"POST /api/models/pause/{model...}":  operator,
		"POST /api/models/resume":            operator,
		"POST /api/models/resume/{model...}": operator,
		"GET /api/profiles":                  operator,
		"PUT /api/profiles/active":           operator,
		"POST /api/inflight/{id}/cancel":     operator,
		"GET /api/events":                    operator,
		"GET /api/events/logs":               operator,
		"GET /api/metrics/activity":          operator,
		"GET /api/metrics/stats":             operator,
		// "GET /api/metrics/overview" and "GET /api/metrics/diagnostics"
		// arrive with the activity-graphs UI block (upstream #1435); the
		// fork reads the same store contracts through /api/metrics/stats.
		"GET /api/performance":           operator,
		"GET /api/version":               operator,
		"GET /api/hardware":              operator,
		"GET /api/tailcat":               operator,
		"GET /api/peers":                 operator,
		"POST /api/peers/{peer}/refresh": operator,
		"GET /api/captures/{id}":         operator,
		// "DELETE /api/captures/{id}" (capture deletion) is upstream-only so
		// far; the fork keeps captures immutable until that port.
		"/api/mcp": operator,
	}
	for _, path := range modelPostJSONRoutes {
		want["POST "+path] = inference
	}
	for _, path := range modelPostFormRoutes {
		want["POST "+path] = inference
	}
	for _, path := range modelGetRoutes {
		want["GET "+path] = inference
	}

	// Fork addenda: routes the fork registers that upstream's table does not
	// have — ollama-compat endpoints, capture pinning, PWA assets and the
	// legacy unload alias.
	forkOnly := map[string]string{
		// ollama-compat API (internal/ollama handlers, inference grant)
		"POST /api/chat":               inference,
		"POST /api/generate":           inference,
		"POST /api/embed":              inference,
		"POST /api/embeddings":         inference,
		"POST /api/pull":               inference,
		"POST /api/push":               inference,
		"POST /api/create":             inference,
		"POST /api/copy":               inference,
		"POST /api/show":               inference,
		"DELETE /api/delete":           inference,
		"GET /api/tags":                inference,
		"GET /api/ps":                  inference,
		"POST /api/blobs/{digest}":     inference,
		"HEAD /api/blobs/{digest}":     inference,
		"DELETE /v1/videos/{video_id}": inference,

		// persisted captures pinning
		"POST /api/captures/{id}/pin":   operator,
		"DELETE /api/captures/{id}/pin": operator,

		// usage pricing table
		"GET /api/metrics/pricing": operator,

		// legacy unload alias
		"POST /models/unload": operator,

		// PWA/root assets served from the embedded UI build
		"GET /favicon.svg":                  public,
		"GET /favicon-96x96.png":            public,
		"GET /apple-touch-icon.png":         public,
		"GET /site.webmanifest":             public,
		"GET /web-app-manifest-192x192.png": public,
		"GET /web-app-manifest-512x512.png": public,
	}
	for pattern, grant := range forkOnly {
		want[pattern] = grant
	}

	for pattern, got := range s.routeAccess {
		w, ok := want[pattern]
		if !ok {
			t.Errorf("route %q (grant %q) is missing from this test; add it with the grant it needs", pattern, got)
			continue
		}
		assert.Equal(t, w, got, "route %q", pattern)
	}
	for pattern := range want {
		assert.Contains(t, s.routeAccess, pattern, "route %q is no longer registered", pattern)
	}
}

// grantServer is a test server whose auth chain allows every request with
// exactly grants.
func grantServer(t *testing.T, cfg config.Config, local *stubRouter, grants ...grant.Grant) *Server {
	t.Helper()
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
	t.Cleanup(func() { s.store.Close() })
	s.authHooks = []auth.Hook{&stubHook{decision: auth.Allow, grants: grants}}
	s.routes()
	return s
}

func TestServer_RouteGrants(t *testing.T) {
	chat := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	get := func(path string) func() *http.Request {
		return func() *http.Request { return httptest.NewRequest(http.MethodGet, path, nil) }
	}

	signIn := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, uiSessionPath, nil)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Authorization", "Bearer key")
		return r
	}

	cases := []struct {
		name     string
		grants   []grant.Grant
		req      func() *http.Request
		wantCode int
		wantBody string
	}{
		{"inference with model", []grant.Grant{grant.Inference, grant.Model("m1")}, chat, http.StatusOK, ""},
		{"inference without the model", []grant.Grant{grant.Inference, grant.Model("m2")}, chat, http.StatusForbidden, "model not allowed"},
		{"model without inference", []grant.Grant{grant.Model("m1"), grant.Operator}, chat, http.StatusForbidden, "inference not granted"},
		{"operator page", []grant.Grant{grant.Operator}, get("/running"), http.StatusOK, ""},
		{"operator page without operator", []grant.Grant{grant.Inference, grant.Upstream, grant.Model("**")}, get("/running"), http.StatusForbidden, "operator not granted"},
		{"ui without operator", []grant.Grant{grant.Inference, grant.Model("**")}, get(uiSessionPath), http.StatusForbidden, "operator not granted"},
		{"ui sign-in without operator", []grant.Grant{grant.Inference, grant.Model("**")}, signIn, http.StatusForbidden, "operator not granted"},
		{"ui sign-in with operator", []grant.Grant{grant.Operator}, signIn, http.StatusNoContent, ""},
		{"upstream without upstream", []grant.Grant{grant.Inference, grant.Model("**")}, get("/upstream/m1/"), http.StatusForbidden, "upstream not granted"},
		{"full access reaches operator pages", grant.FullAccess, get("/running"), http.StatusOK, ""},
		{"public route needs nothing", nil, get("/health"), http.StatusOK, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := grantServer(t, config.Config{}, newStubRouter([]string{"m1"}, "ok"), c.grants...)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, c.req())
			assert.Equal(t, c.wantCode, w.Code, w.Body.String())
			if c.wantBody != "" {
				assert.Contains(t, w.Body.String(), c.wantBody)
			}
		})
	}
}

func TestServer_ListModelsFilteredByGrants(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: true
models:
  a:
    cmd: echo ${PORT}
    aliases: [alias-a]
  b:
    cmd: echo ${PORT}
peers:
  remote:
    proxy: http://example.com
    models: [x, y]
selectors:
  sel-b:
    strategy: pin
    targets: [b]
`))
	require.NoError(t, err)

	list := func(grants ...grant.Grant) []string {
		s := grantServer(t, cfg, newStubRouter(nil, ""), grants...)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, m := range resp.Data {
			ids = append(ids, m.ID)
		}
		sort.Strings(ids)
		return ids
	}

	assert.Equal(t, []string{"a", "alias-a", "remote/x"},
		list(grant.Inference, grant.Model("a"), grant.Model("remote/x")))
	assert.Equal(t, []string{"b", "sel-b"}, list(grant.Inference, grant.Model("b")))
	assert.Equal(t, []string{"a", "alias-a", "b", "remote/x", "remote/y", "sel-b"}, list(grant.FullAccess...))
	assert.Empty(t, list(grant.Inference))
}

// A name is listed when requesting it would pass the model grant check:
// requests for a pinned name go to its target, and a pin selector only ever
// picks its first target.
func TestServer_ListModelsFollowsPins(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: true
models:
  a:
    cmd: echo ${PORT}
    aliases: [alias-a]
  b:
    cmd: echo ${PORT}
selectors:
  first-a:
    strategy: pin
    targets: [a, b]
profiles:
  p:
    pins:
      a: b
      extra: a
`))
	require.NoError(t, err)

	list := func(grants ...grant.Grant) []string {
		s := grantServer(t, cfg, newStubRouter(nil, ""), grants...)
		_, err := s.setActiveProfile("p")
		require.NoError(t, err)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, m := range resp.Data {
			ids = append(ids, m.ID)
		}
		sort.Strings(ids)
		return ids
	}

	// a is pinned to b; alias-a and extra still reach a.
	assert.Equal(t, []string{"a", "b"}, list(grant.Inference, grant.Model("b")))
	assert.Equal(t, []string{"alias-a", "extra", "first-a"}, list(grant.Inference, grant.Model("a")))
}

func TestServer_ConfiguredVoicesNeedModelGrant(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"tts": {Capabilities: config.ModelCapConfig{Voices: []string{"voicea"}}},
	}}
	voices := func(grants ...grant.Grant) *httptest.ResponseRecorder {
		s := grantServer(t, cfg, newStubRouter([]string{"tts"}, "upstream"), grants...)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/audio/voices?model=tts", nil))
		return w
	}

	w := voices(grant.Inference, grant.Model("other"))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.NotContains(t, w.Body.String(), "voicea")

	w = voices(grant.Inference, grant.Model("tts"))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "voicea")
}
