package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type profileSwitchCache struct {
	onFirstGet func()
	switched   bool
}

func (c *profileSwitchCache) Get(context.Context, string) (store.CacheEntry, bool, error) {
	if !c.switched {
		c.switched = true
		if c.onFirstGet != nil {
			c.onFirstGet()
		}
	}
	return store.CacheEntry{}, false, nil
}

func (c *profileSwitchCache) Set(context.Context, store.CacheEntry) error { return nil }
func (c *profileSwitchCache) Delete(context.Context, string) error        { return nil }
func (c *profileSwitchCache) Prune(context.Context) error                 { return nil }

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

		"POST /v1/videos":             inference,
		"GET /v1/videos/{id}":         inference,
		"GET /v1/videos/{id}/content": inference,
		"DELETE /v1/videos/{id}":      inference,

		"POST /sdcpp/v1/img_gen":          inference,
		"POST /sdcpp/v1/vid_gen":          inference,
		"GET /sdcpp/v1/jobs/{id}":         inference,
		"POST /sdcpp/v1/jobs/{id}/cancel": inference,

		"GET /health":      public,
		"GET /wol-health":  public,
		"GET /{$}":         public,
		"/ui":              public,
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
		"GET /api/metrics/overview":          operator,
		"GET /api/metrics/diagnostics":       operator,
		"GET /api/performance":               operator,
		"GET /api/version":                   operator,
		"GET /api/hardware":                  operator,
		"GET /api/tailcat":                   operator,
		"GET /api/peers":                     operator,
		"POST /api/peers/{peer}/refresh":     operator,
		"GET /api/captures/{id}":             operator,
		"DELETE /api/captures/{id}":          operator,
		"/api/mcp":                           operator,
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

func TestServer_ListModelsPinnedAliasUsesTargetData(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: true
models:
  a:
    unlisted: true
    cmd: echo ${PORT}
    name: A Name
    description: A description
    metadata:
      origin: a
    aliases: [public]
    capabilities:
      disableAuto: true
      context: 4096
  b:
    cmd: echo ${PORT}
    name: B Name
    description: B description
    metadata:
      origin: b
    capabilities:
      disableAuto: true
      context: 8192
profiles:
  p:
    pins:
      public: b
`))
	require.NoError(t, err)

	s := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("b"))
	_, err = s.setActiveProfile("p")
	require.NoError(t, err)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	var alias *modelRecord
	for i := range resp.Data {
		switch resp.Data[i].ID {
		case "a":
			t.Fatalf("unlisted source model a must not be listed: %+v", resp.Data[i])
		case "public":
			alias = &resp.Data[i]
		}
	}
	require.NotNil(t, alias, "pinned alias public should be listed: %s", w.Body.String())
	assert.Equal(t, "B Name", alias.Name)
	assert.Equal(t, "B description", alias.Description)
	assert.Equal(t, 8192, alias.ContextLength)
	llamaswap, ok := alias.Meta["llamaswap"].(map[string]any)
	require.True(t, ok, "alias meta = %#v", alias.Meta)
	assert.Equal(t, "b", llamaswap["modelID"])
	assert.Equal(t, "b", llamaswap["origin"])

	aOnly := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("a"))
	_, err = aOnly.setActiveProfile("p")
	require.NoError(t, err)
	w = httptest.NewRecorder()
	aOnly.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"id":"public"`)
}

func TestServer_ListModelsPinnedNonLocalAliasHiddenUnlessAliasesListed(t *testing.T) {
	for _, include := range []bool{false, true} {
		name := "hidden when aliases are not listed"
		if include {
			name = "listed when aliases are listed"
		}
		t.Run(name, func(t *testing.T) {
			cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: false
models:
  router:
    unlisted: true
    cmd: echo ${PORT}
    aliases: [public]
selectors:
  target:
    strategy: pin
    targets: [router]
profiles:
  p:
    pins:
      public: target
`))
			require.NoError(t, err)
			cfg.IncludeAliasesInList = include

			s := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("router"))
			_, err = s.setActiveProfile("p")
			require.NoError(t, err)

			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, include, strings.Contains(w.Body.String(), `"id":"public"`), w.Body.String())
		})
	}
}

func TestServer_ListModelsStandalonePinsSkipDisabledSelectors(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: true
models:
  a:
    cmd: echo ${PORT}
  router:
    unlisted: true
    cmd: echo ${PORT}
    aliases: [public]
peers:
  remote:
    proxy: http://example.com
    models: [chat]
selectors:
  disabled-fit:
    strategy: fit
    targets: [router]
  enabled-pin:
    strategy: pin
    targets: [router]
  s1:
    strategy: pin
    targets: [router]
profiles:
  p:
    pins:
      public: disabled-fit
      a: disabled-fit
      s1: disabled-fit
      visible-sel: enabled-pin
      visible-peer: remote/chat
`))
	require.NoError(t, err)
	s := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("router"), grant.Model("remote/chat"))
	_, err = s.setActiveProfile("p")
	require.NoError(t, err)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"id":"public"`)
	assert.NotContains(t, w.Body.String(), `"id":"a"`)
	assert.NotContains(t, w.Body.String(), `"id":"s1"`)
	assert.Contains(t, w.Body.String(), `"id":"visible-sel"`)
	assert.Contains(t, w.Body.String(), `"id":"visible-peer"`)
}

func TestServer_ListModelsExplicitlyDisabledAliasHidden(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
includeAliasesInList: true
models:
  router:
    unlisted: true
    cmd: echo ${PORT}
    aliases: [public, alias-one]
profiles:
  p:
    pins:
      public: ~
`))
	require.NoError(t, err)

	s := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("router"))
	_, err = s.setActiveProfile("p")
	require.NoError(t, err)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"id":"public"`)
	assert.Contains(t, w.Body.String(), `"id":"alias-one"`)
}

func TestServer_ListModelsProfileSwitchDuringListingKeepsSnapshot(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  a:
    cmd: echo ${PORT}
profiles:
  p:
    pins:
      original: a
  q:
    pins:
      replacement: a
`))
	require.NoError(t, err)
	s := grantServer(t, cfg, newStubRouter(nil, ""), grant.Inference, grant.Model("a"))
	_, err = s.setActiveProfile("p")
	require.NoError(t, err)

	cache := &profileSwitchCache{}
	cache.onFirstGet = func() {
		_, err := s.setActiveProfile("q")
		require.NoError(t, err)
	}
	s.capcompat = capcompat.New(cache, s.logs.ProxyLogs)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "q", s.ActiveProfile(), "cache read should switch the active profile during listing")
	assert.Contains(t, w.Body.String(), `"id":"original"`)
	assert.NotContains(t, w.Body.String(), `"id":"replacement"`)
}

func TestServer_ModelNameGrantedWithPinsUsesSnapshot(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  a:
    cmd: echo ${PORT}
    aliases: [public]
  b:
    cmd: echo ${PORT}
profiles:
  p:
    pins:
      public: b
`))
	require.NoError(t, err)
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	t.Cleanup(func() { s.store.Close() })

	_, err = s.setActiveProfile("p")
	require.NoError(t, err)
	pins := cfg.Profiles["p"].Pins
	_, err = s.setActiveProfile("")
	require.NoError(t, err)

	reqWithGrant := func(model string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		id := &auth.Identity{}
		id.Grants().Set(grant.Model(model))
		return r.WithContext(auth.NewContext(r.Context(), id))
	}

	// Deactivated profile grants public through source model a, while the
	// captured pins still route public to b.
	assert.True(t, s.modelNameGranted(reqWithGrant("a"), "public"))
	assert.False(t, s.modelNameGrantedWithPins(reqWithGrant("a"), pins, "public"))
	assert.True(t, s.modelNameGrantedWithPins(reqWithGrant("b"), pins, "public"))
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
