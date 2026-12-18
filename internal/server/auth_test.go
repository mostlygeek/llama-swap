package server

import (
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		CreateAuthMiddleware(hooks, nil, nil, logger)(final).ServeHTTP(w, r)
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
		var operator, model bool
		check := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			operator, model = auth.Has(r, grant.Operator), auth.Has(r, grant.Model("m"))
		})
		hooks := []auth.Hook{
			&stubHook{decision: auth.Pass, grants: []grant.Grant{grant.Operator}},
			&stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Model("m")}},
		}
		CreateAuthMiddleware(hooks, nil, nil, logger)(check).ServeHTTP(httptest.NewRecorder(), withKey(""))
		if operator || !model {
			t.Errorf("operator = %v, model = %v; want false, true", operator, model)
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
		authFile := filepath.Join(t.TempDir(), "auth.yaml")
		if err := os.WriteFile(authFile, []byte("keys:\n  - {name: u, key: secret, grants: [inference, operator, upstream, {model: \"**\"}]}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		authFileHooks, err := auth.NewHooks([]config.AuthHook{{
			Use:      config.AuthHookAuthFile,
			Settings: &config.AuthAuthFileSettings{Path: authFile},
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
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
			"apiKeys":  {apiKeys, http.StatusForbidden},
			"authFile": {authFileHooks, http.StatusForbidden},
			"allow":    {mustAuthHooks(config.Config{}), http.StatusOK},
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
// stubGrantHook is an auth.GrantHook with a fixed answer.
type stubGrantHook struct {
	bag   *grant.Bag
	err   error
	calls int
}

func (p *stubGrantHook) Name() string { return "grants[0]:stub" }

func (p *stubGrantHook) Grants(*http.Request, *auth.Identity) (*grant.Bag, error) {
	p.calls++
	return p.bag, p.err
}

func TestServer_AuthMiddlewareGrantHooks(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	bagOf := func(gs ...grant.Grant) *grant.Bag {
		b := &grant.Bag{}
		for _, g := range gs {
			b.Set(g)
		}
		return b
	}
	run := func(hooks []auth.Hook, grantHooks []auth.GrantHook) (*httptest.ResponseRecorder, *auth.Identity) {
		var got *auth.Identity
		h := CreateAuthMiddleware(hooks, grantHooks, nil, logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = auth.FromRequest(r)
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w, got
	}

	t.Run("matching grant hooks add to the allowing hook's grants", func(t *testing.T) {
		allow := &stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Inference}}
		w, id := run([]auth.Hook{allow}, []auth.GrantHook{
			&stubGrantHook{bag: bagOf(grant.Operator)},
			&stubGrantHook{},
			&stubGrantHook{bag: bagOf(grant.Model("m"))},
		})
		require.Equal(t, http.StatusOK, w.Code)
		require.NotNil(t, id)
		assert.True(t, id.Grants().Has(grant.Inference))
		assert.True(t, id.Grants().Has(grant.Operator))
		assert.True(t, id.Grants().Has(grant.Model("m")))
		assert.False(t, id.Grants().Has(grant.Upstream))
	})

	t.Run("ungranted header flags are not forwarded", func(t *testing.T) {
		var got http.Header
		h := CreateAuthMiddleware([]auth.Hook{&stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Inference}}}, nil, nil, logger)(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("X-Llama-Swap-No-Capture", "true")
		h.ServeHTTP(httptest.NewRecorder(), r)
		require.NotNil(t, got)
		assert.Empty(t, got.Get("X-Llama-Swap-No-Capture"))
	})

	t.Run("grant hooks never let in a refused request", func(t *testing.T) {
		p := &stubGrantHook{bag: bagOf(grant.Operator)}
		w, id := run([]auth.Hook{&stubHook{decision: auth.Deny}}, []auth.GrantHook{p})
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.Nil(t, id)
		assert.Zero(t, p.calls)
	})

	t.Run("a grant hook error is a 500", func(t *testing.T) {
		after := &stubGrantHook{}
		w, id := run([]auth.Hook{&stubHook{decision: auth.Allow}}, []auth.GrantHook{&stubGrantHook{err: errors.New("boom")}, after})
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Nil(t, id)
		assert.Zero(t, after.calls)
	})

	t.Run("the Tailcat node key reaches grant hooks and handlers", func(t *testing.T) {
		node := "nodekey:" + strings.Repeat("ab", 32)
		cfg, err := config.LoadConfigFromReader(strings.NewReader(`
grants:
  - use: tailcatNode
    settings: {nodes: [` + node + `]}
    grants: [operator]
`))
		require.NoError(t, err)
		grantHooks, err := auth.NewGrantHooks(cfg.Grants)
		require.NoError(t, err)
		var got *auth.Identity
		h := CreateAuthMiddleware([]auth.Hook{&stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Inference}}}, grantHooks, nil, logger)(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = auth.FromRequest(r) }))

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		h.ServeHTTP(httptest.NewRecorder(), r.WithContext(tailcat.ContextWithNodeKey(r.Context(), node)))
		require.NotNil(t, got)
		assert.Equal(t, node, got.TailcatNode())
		assert.True(t, got.Grants().Has(grant.Operator))

		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		require.NotNil(t, got)
		assert.Empty(t, got.TailcatNode())
		assert.False(t, got.Grants().Has(grant.Operator))
	})

	t.Run("built from config", func(t *testing.T) {
		cfg, err := config.LoadConfigFromReader(strings.NewReader(`
grants:
  - use: sourceIP
    settings: {cidrs: [192.0.2.0/24]}
    grants: [operator]
`))
		require.NoError(t, err)
		grantHooks, err := auth.NewGrantHooks(cfg.Grants)
		require.NoError(t, err)
		allow := &stubHook{decision: auth.Allow, grants: []grant.Grant{grant.Inference}}
		_, id := run([]auth.Hook{allow}, grantHooks) // httptest requests come from 192.0.2.1
		require.NotNil(t, id)
		assert.True(t, id.Grants().Has(grant.Operator))
	})
}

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

func TestServer_UISession(t *testing.T) {
	serverWithKey := func(key string) *Server {
		return newTestServerWithConfig(config.Config{RequiredAPIKeys: []string{key}}, newStubRouter(nil, ""), newStubRouter(nil, ""))
	}
	current := serverWithKey("first-key")
	request := func(s *Server, method, path, site, key string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Sec-Fetch-Site", site)
		r.Header.Set("Sec-Fetch-Mode", "cors")
		r.Header.Set("Referer", "https://swap.example/prefix/ui/")
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	w := request(current, http.MethodGet, uiSessionPath, "same-origin", "", nil)
	if w.Code != http.StatusUnauthorized || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer ") ||
		w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("session probe: status = %d, headers = %v", w.Code, w.Header())
	}

	w = request(current, http.MethodGet, uiSessionPath, "same-origin", "first-key", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bare API key on a session probe: status = %d, expected 401", w.Code)
	}

	w = request(current, http.MethodPost, uiSessionPath, "same-origin", "wrong-key", nil)
	if w.Code != http.StatusUnauthorized || len(w.Result().Cookies()) != 0 {
		t.Fatalf("invalid login: status = %d, expected 401 without a cookie", w.Code)
	}

	w = request(current, http.MethodPost, uiSessionPath, "same-site", "first-key", nil)
	if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
		t.Fatalf("cross-origin login: status = %d, expected 403 without a cookie", w.Code)
	}

	w = request(current, http.MethodPost, uiSessionPath, "same-origin", "first-key", nil)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusNoContent || len(cookies) != 1 {
		t.Fatalf("valid login: status = %d, cookies = %d", w.Code, len(cookies))
	}
	cookie := cookies[0]
	if cookie.Name != uiSessionCookie || cookie.Path != "/prefix/" ||
		!cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie attributes")
	}

	w = request(current, http.MethodGet, "/api/version", "same-origin", "", cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("API with session cookie: status = %d", w.Code)
	}

	w = request(current, http.MethodGet, "/api/version", "same-site", "", cookie)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("API with cross-origin cookie: status = %d", w.Code)
	}

	w = request(serverWithKey("rotated-key"), http.MethodGet, uiSessionPath, "same-origin", "", cookie)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("session after key rotation: status = %d", w.Code)
	}

	r := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(cookie)
	r.AddCookie(&http.Cookie{Name: "upstream", Value: "existing"})
	w = httptest.NewRecorder()
	CreateAuthMiddleware(current.authHooks, current.grantHooks, nil, logmon.NewWriter(io.Discard))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "upstream=existing" || r.Header.Get("Authorization") != "" {
			t.Error("browser session credentials reached the downstream handler")
		}
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("session request did not reach the downstream handler: status = %d", w.Code)
	}
}

func TestServer_UIAuthChallenge(t *testing.T) {
	s := newTestServerWithConfig(config.Config{RequiredAPIKeys: []string{"secret"}}, newStubRouter(nil, ""), newStubRouter(nil, ""))
	for _, tc := range []struct {
		name    string
		headers map[string]string
		scheme  string
	}{
		{"plain HTTP UI fetch", map[string]string{uiRequestHeader: "1"}, "Bearer"},
		{"browser websocket", map[string]string{"Origin": "http://swap.test", "Connection": "Upgrade", "Upgrade": "websocket"}, "Bearer"},
		{"Basic client", map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte("user:invalid"))}, "Basic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://swap.test/api/version", nil)
			for name, value := range tc.headers {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if got := w.Header().Get("WWW-Authenticate"); w.Code != http.StatusUnauthorized || !strings.HasPrefix(got, tc.scheme+" ") {
				t.Fatalf("status = %d, challenge = %q, want 401 with a %s challenge", w.Code, got, tc.scheme)
			}
		})
	}
}

func TestServer_UISignInRateLimit(t *testing.T) {
	var attempts int
	now := time.Now()
	limits := newUISignInLimits()
	h := limitUISignIn(func(peer string) bool {
		return limits.allow(peer, now)
	}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		w.WriteHeader(http.StatusUnauthorized)
	}))

	request := func(origin, peer, forwarded string, want int) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://swap.test"+uiSessionPath, nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Authorization", "Bearer invalid")
		r.Header.Set("X-Forwarded-For", forwarded)
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("status = %d, want %d", w.Code, want)
		}
		if want == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "1" {
			t.Fatalf("unexpected Retry-After: %q", w.Header().Get("Retry-After"))
		}
	}

	request("http://other.test", "192.0.2.1:1234", "", http.StatusForbidden)
	for range 10 {
		request("http://swap.test", "192.0.2.1:1234", "", http.StatusUnauthorized)
	}
	request("http://swap.test", "192.0.2.1:4321", "192.0.2.2", http.StatusTooManyRequests)
	request("http://swap.test", "192.0.2.2:1234", "192.0.2.1", http.StatusUnauthorized)
	if attempts != 11 {
		t.Errorf("auth handler received %d attempts, want 11", attempts)
	}
}

func TestServer_UISignInRateLimitBounds(t *testing.T) {
	limits := newUISignInLimits()
	now := time.Now()
	first := "10.0.0.0:1234"
	for i := range uiSignInPeerLimit {
		addr := netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)})
		if !limits.allow(net.JoinHostPort(addr.String(), "1234"), now) {
			t.Fatalf("new peer %s denied", addr)
		}
	}

	const overflow = "192.0.2.2:1234"
	for range 10 {
		if !limits.allow(overflow, now) {
			t.Fatal("overflow allowance exhausted early")
		}
	}
	if limits.allow(overflow, now) {
		t.Fatal("overflow peer exceeded its shared allowance")
	}
	if !limits.allow(first, now) {
		t.Fatal("full table blocked an existing peer with its own allowance")
	}
	if got := len(limits.peers); got != uiSignInPeerLimit {
		t.Fatalf("table has %d entries, want %d", got, uiSignInPeerLimit)
	}

	if !limits.allow(overflow, now.Add(uiSignInIdleTime)) || len(limits.peers) != 1 {
		t.Fatal("idle peers were not cleared for a new arrival")
	}
}
