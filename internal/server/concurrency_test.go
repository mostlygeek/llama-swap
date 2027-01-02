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
				r.Header.Set("Origin", "https://example.org")
				w := httptest.NewRecorder()
				serve(w, r)
				assert.Equal(t, http.StatusTooManyRequests, w.Code)
				assert.Equal(t, "1", w.Header().Get("Retry-After"))
				assert.NotEmpty(t, w.Header().Get("Access-Control-Allow-Origin"))
				assert.EqualValues(t, body.Size(), body.Len(), "a saturated server should not inspect the upload")
			}
		})
	}
}

func TestServer_TailcatAuthenticatesBeforePreparingUpload(t *testing.T) {
	s := newTailcatPolicyServer(t, "\napiKeys: [secret]\nglobalConcurrencyLimit: 1\n")
	defer s.store.Close()
	defer s.CloseStreams()
	body := strings.NewReader(`{"model":"public"}`)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	w := httptest.NewRecorder()
	s.ServeTailcatHTTP(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.EqualValues(t, body.Size(), body.Len())
}

// Two uploads can start while an inference slot is free. Preparing the
// slower one must not hold it, or admit both when the second one is busy.
func TestServer_ConcurrencyRechecksAfterPreparation(t *testing.T) {
	preparing, resume := make(chan struct{}), make(chan struct{})
	running, finish := make(chan struct{}), make(chan struct{})
	prepare := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				close(preparing)
				<-resume
			}
			next.ServeHTTP(w, r)
		})
	}
	handler := CreateConcurrencyLimitMiddleware(1, prepare)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fast" {
			close(running)
			<-finish
		}
		w.WriteHeader(http.StatusOK)
	}))
	request := func(path string) <-chan int {
		done := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
			done <- w.Code
		}()
		return done
	}

	slow := request("/slow")
	select {
	case <-preparing:
	case status := <-slow:
		t.Fatalf("slow request skipped preparation with status %d", status)
	}
	fast := request("/fast")
	select {
	case <-running:
		close(resume)
		assert.Equal(t, http.StatusTooManyRequests, <-slow)
		close(finish)
		assert.Equal(t, http.StatusOK, <-fast)
	case status := <-fast:
		close(resume)
		<-slow
		t.Fatalf("fast request returned %d during preparation", status)
	}
}
