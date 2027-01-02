package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
)

func TestServer_ConcurrencyLimitMiddleware(t *testing.T) {
	t.Run("allows requests up to the limit", func(t *testing.T) {
		final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mw := CreateConcurrencyLimitMiddleware(2)
		handler := mw(final)

		for i := 0; i < 2; i++ {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			assert.Equal(t, http.StatusOK, w.Code)
		}
	})

	t.Run("rejects with 429 once the limit is reached", func(t *testing.T) {
		// blocks until released, so the slot stays held while the next request
		// is admitted
		release := make(chan struct{})
		started := make(chan struct{})
		final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		})
		mw := CreateConcurrencyLimitMiddleware(1)
		handler := mw(final)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
		}()

		<-started

		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)

		assert.Equal(t, http.StatusTooManyRequests, w.Code)
		assert.Equal(t, "1", w.Header().Get("Retry-After"))

		close(release)
		wg.Wait()
	})

	t.Run("released slot can be reacquired", func(t *testing.T) {
		final := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mw := CreateConcurrencyLimitMiddleware(1)
		handler := mw(final)

		for i := 0; i < 3; i++ {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			assert.Equal(t, http.StatusOK, w.Code)
		}
	})
}

func TestServer_GlobalLimitBeforeBodyRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first func(*Server, http.ResponseWriter, *http.Request)
	}{
		{"HTTP holds slot", (*Server).ServeHTTP},
		{"Tailcat holds slot", (*Server).ServeTailcatHTTP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			local := newStubRouter([]string{"m"}, "")
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
				w.WriteHeader(http.StatusOK)
			}
			cfg := config.Config{GlobalConcurrencyLimit: 1, Models: map[string]config.ModelConfig{"m": {}}}
			cfg.Tailcat = &config.TailcatConfig{Allow: []string{"*"}, Models: []string{"m"}}
			cfg.SetTailcatEnabled(true)
			s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
			defer s.store.Close()
			defer s.CloseStreams()
			const path = "/v1/chat/completions"
			done := make(chan struct{})
			go func() {
				defer close(done)
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"m"}`))
				req.Header.Set("Content-Type", "application/json")
				tc.first(s, httptest.NewRecorder(), req)
			}()
			defer func() { close(release); <-done }()
			select {
			case <-started:
			case <-done:
				t.Fatal("first request did not reach the model")
			}

			for _, serve := range []http.HandlerFunc{s.ServeHTTP, s.ServeTailcatHTTP} {
				body := strings.NewReader(`{"model":"m"}`)
				r := httptest.NewRequest(http.MethodPost, path, body)
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				w := httptest.NewRecorder()
				serve(w, r)
				assert.Equal(t, http.StatusTooManyRequests, w.Code)
				assert.Equal(t, "1", w.Header().Get("Retry-After"))
				assert.EqualValues(t, body.Size(), body.Len(), "a saturated server should not inspect the upload")
			}
		})
	}
}
