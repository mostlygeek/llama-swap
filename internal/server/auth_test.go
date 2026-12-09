package server

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
)

func TestServer_RequestContextMiddleware(t *testing.T) {
	cfg := config.Config{
		Models: map[string]config.ModelConfig{
			"llama3": {},
		},
	}

	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	mw := CreateRequestContextMiddleware(cfg)

	t.Run("known model passes through", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"llama3"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mw(final).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
	})

	t.Run("missing model returns 404", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mw(final).ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})
}

// stubHook is an auth.Hook with a fixed answer that counts its calls and
// sets the given grants whatever it decides.
type stubHook struct {
	decision auth.Decision
	err      error
	grants   []grant.Grant
	calls    int
}

func (h *stubHook) Name() string { return "stub" }

func (h *stubHook) Auth(_ *http.Request, id *auth.Identity) (auth.Decision, error) {
	h.calls++
	for _, g := range h.grants {
		id.Grants().Set(g)
	}
	return h.decision, h.err
}

func TestServer_AuthMiddleware(t *testing.T) {
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	logger := logmon.NewWriter(io.Discard)
	serve := func(hooks []auth.Hook, r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		CreateAuthMiddleware(hooks, logger)(final).ServeHTTP(w, r)
		return w
	}
	withKey := func(key string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		return r
	}

	t.Run("no auth configured passes through", func(t *testing.T) {
		if w := serve(mustAuthHooks(config.Config{}), withKey("")); w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
	})

	apiKeys := mustAuthHooks(config.Config{RequiredAPIKeys: []string{"secret"}})

	t.Run("valid key", func(t *testing.T) {
		if w := serve(apiKeys, withKey("secret")); w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
	})

	t.Run("invalid key", func(t *testing.T) {
		w := serve(apiKeys, withKey("wrong"))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", w.Code)
		}
		if w.Header().Get("WWW-Authenticate") == "" {
			t.Error("missing WWW-Authenticate header")
		}
	})

	t.Run("deny and pass move on to the next hook", func(t *testing.T) {
		deny, pass, allow := &stubHook{decision: auth.Deny}, &stubHook{decision: auth.Pass}, &stubHook{decision: auth.Allow}
		if w := serve([]auth.Hook{deny, pass, allow}, withKey("")); w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
		if deny.calls != 1 || pass.calls != 1 || allow.calls != 1 {
			t.Errorf("calls = %d/%d/%d, want 1/1/1", deny.calls, pass.calls, allow.calls)
		}
	})

	t.Run("first allow ends the chain", func(t *testing.T) {
		allow, after := &stubHook{decision: auth.Allow}, &stubHook{decision: auth.Allow}
		serve([]auth.Hook{allow, after}, withKey(""))
		if after.calls != 0 {
			t.Errorf("hook after allow ran %d times", after.calls)
		}
	})

	t.Run("only the allowing hook's grants reach the handler", func(t *testing.T) {
		var root, model bool
		check := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			root, model = auth.Has(r, grant.Root), auth.Has(r, grant.Model("m"))
		})
		hooks := []auth.Hook{
			&stubHook{decision: auth.Pass, grants: []grant.Grant{grant.Root}},
			&stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Model("m")}},
		}
		CreateAuthMiddleware(hooks, logger)(check).ServeHTTP(httptest.NewRecorder(), withKey(""))
		if root || !model {
			t.Errorf("root = %v, model = %v; want false, true", root, model)
		}
	})

	t.Run("end of chain is a 401", func(t *testing.T) {
		hooks := []auth.Hook{&stubHook{decision: auth.Deny}, &stubHook{decision: auth.Pass}}
		if w := serve(hooks, withKey("")); w.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", w.Code)
		}
	})

	t.Run("hook error is a 500 and stops the chain", func(t *testing.T) {
		after := &stubHook{decision: auth.Allow}
		hooks := []auth.Hook{&stubHook{err: errors.New("boom")}, after}
		if w := serve(hooks, withKey("")); w.Code != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", w.Code)
		}
		if after.calls != 0 {
			t.Errorf("hook after the error ran %d times", after.calls)
		}
	})

	t.Run("cross-site Basic check", func(t *testing.T) {
		crossSiteBasic := func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/unload", nil)
			r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("user:secret")))
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			return r
		}
		for name, c := range map[string]struct {
			hooks []auth.Hook
			want  int
		}{
			"apiKeys": {apiKeys, http.StatusForbidden},
			"allow":   {mustAuthHooks(config.Config{}), http.StatusOK},
		} {
			if w := serve(c.hooks, crossSiteBasic()); w.Code != c.want {
				t.Errorf("%s: status = %d, want %d", name, w.Code, c.want)
			}
		}
	})
}

// TestServer_CrossSiteBasicAuthRejected reproduces GHSA-g4gp-qf3f-4x4w: once a
// browser holds Basic credentials from the login prompt it attaches them to
// requests other sites start (an <img>, a form post). Those must not unload
// models or start work, while the UI's own same-origin requests and API
// clients keep working.
func TestServer_CrossSiteBasicAuthRejected(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))

	newServer := func() (*Server, *stubRouter) {
		local := newStubRouter([]string{"m1"}, "")
		s := newTestServerWithConfig(config.Config{RequiredAPIKeys: []string{"secret"}}, local, newStubRouter(nil, ""))
		return s, local
	}

	cases := []struct {
		name, method, path, auth, site, origin string
		wantCode                               int
		wantUnload                             int32
	}{
		{"img to /unload", http.MethodGet, "/unload", basic, "cross-site", "", http.StatusForbidden, 0},
		{"form post unload", http.MethodPost, "/api/models/unload", basic, "cross-site", "https://evil.example", http.StatusForbidden, 0},
		{"same-site post unload", http.MethodPost, "/api/models/unload", basic, "same-site", "http://localhost:3000", http.StatusForbidden, 0},
		{"old browser foreign origin", http.MethodPost, "/api/models/unload", basic, "", "https://evil.example", http.StatusForbidden, 0},
		{"ui same-origin", http.MethodPost, "/api/models/unload", basic, "same-origin", "http://example.com", http.StatusOK, 1},
		{"typed url", http.MethodGet, "/unload", basic, "none", "", http.StatusOK, 1},
		{"non-browser basic", http.MethodPost, "/api/models/unload", basic, "", "", http.StatusOK, 1},
		{"bearer cross-site", http.MethodPost, "/api/models/unload", "Bearer secret", "cross-site", "https://evil.example", http.StatusOK, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, local := newServer()
			r := httptest.NewRequest(c.method, c.path, nil)
			r.Header.Set("Authorization", c.auth)
			if c.site != "" {
				r.Header.Set("Sec-Fetch-Site", c.site)
			}
			if c.origin != "" {
				r.Header.Set("Origin", c.origin)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != c.wantCode {
				t.Errorf("status = %d, want %d", w.Code, c.wantCode)
			}
			if got := local.unloadCalls.Load(); got != c.wantUnload {
				t.Errorf("unloadCalls = %d, want %d", got, c.wantUnload)
			}
		})
	}
}

func TestServer_IsCrossSiteBasicAuth(t *testing.T) {
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
	lowerBasic := "basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
	cases := []struct {
		name, method, path, auth, site, mode, origin string
		want                                         bool
	}{
		{"x-api-key only", "POST", "/api/models/unload", "", "cross-site", "no-cors", "https://evil.example", false},
		{"lowercase basic scheme cross-site", "GET", "/unload", lowerBasic, "cross-site", "no-cors", "", true},
		{"cross-site json as text/plain", "POST", "/v1/chat/completions", basic, "cross-site", "navigate", "https://evil.example", true},
		{"cross-site link to ui", "GET", "/ui/", basic, "cross-site", "navigate", "", false},
		{"cross-site fetch of ui", "GET", "/ui/", basic, "cross-site", "no-cors", "", true},
		{"cross-site navigate to unload", "GET", "/unload", basic, "cross-site", "navigate", "", true},
		{"old browser same origin", "POST", "/api/models/pause", basic, "", "", "http://localhost:8080", false},
		{"old browser null origin", "POST", "/api/models/pause", basic, "", "", "null", true},
		{"old browser cross-site get", "GET", "/running", basic, "", "", "https://evil.example", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "http://localhost:8080"+c.path, nil)
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if c.mode != "" {
			r.Header.Set("Sec-Fetch-Mode", c.mode)
		}
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if got := isCrossSiteBasicAuth(r); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
