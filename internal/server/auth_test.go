package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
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

// TestServer_AuthMiddleware exercises the hook chain through the fork's
// legacy apiKeys config, which EffectiveAuth converts to a single apiKeys
// hook granting full access.
func TestServer_AuthMiddleware(t *testing.T) {
	final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("no keys configured passes through", func(t *testing.T) {
		hooks, err := auth.NewHooks(config.Config{}.EffectiveAuth(), nil)
		if err != nil {
			t.Fatalf("NewHooks: %v", err)
		}
		mw := CreateAuthMiddleware(hooks, nil, nil, nil)
		w := httptest.NewRecorder()
		mw(final).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
	})

	cfg := config.Config{RequiredAPIKeys: []string{"secret"}}

	t.Run("valid key", func(t *testing.T) {
		hooks, err := auth.NewHooks(cfg.EffectiveAuth(), nil)
		if err != nil {
			t.Fatalf("NewHooks: %v", err)
		}
		mw := CreateAuthMiddleware(hooks, nil, nil, nil)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		mw(final).ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
	})

	t.Run("invalid key", func(t *testing.T) {
		hooks, err := auth.NewHooks(cfg.EffectiveAuth(), nil)
		if err != nil {
			t.Fatalf("NewHooks: %v", err)
		}
		mw := CreateAuthMiddleware(hooks, nil, nil, nil)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer wrong")
		w := httptest.NewRecorder()
		mw(final).ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", w.Code)
		}
		if w.Header().Get("WWW-Authenticate") == "" {
			t.Error("missing WWW-Authenticate header")
		}
	})
}

type stubHook struct {
	decision auth.Decision
	err      error
	grants   []grant.Grant
	calls    int
}

type stubGrantHook struct {
	bag   *grant.Bag
	err   error
	calls int
}

func (h *stubHook) Name() string { return "stub" }

func (h *stubHook) Auth(_ *http.Request, id *auth.Identity) (auth.Decision, error) {
	h.calls++
	for _, g := range h.grants {
		id.Grants().Set(g)
	}
	return h.decision, h.err
}

func (h *stubGrantHook) Name() string { return "stub-grant" }

func (h *stubGrantHook) Grants(_ *http.Request, _ *auth.Identity) (*grant.Bag, error) {
	h.calls++
	return h.bag, h.err
}
