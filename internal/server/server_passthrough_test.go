package server

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

const serverPassthroughFixture = `
models:
  large:
    cmd: echo test
    proxy: http://localhost:1
    aliases: [large-alias]
    serverPassthroughPrefix: "vllm:default"
  small:
    cmd: echo test
    proxy: http://localhost:2
    serverPassthroughPrefix: vllm
  llama:
    cmd: echo test
    proxy: http://localhost:3
    serverPassthroughPrefix: "llamacpp:default"
  explicit:
    cmd: echo test
    proxy: http://localhost:4
    serverPassthroughPrefix: explicit
`

func newServerPassthroughTest(t *testing.T) (*Server, *stubRouter) {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(serverPassthroughFixture))
	if err != nil {
		t.Fatal(err)
	}
	local := newStubRouter([]string{"large", "small", "llama", "explicit"}, "native response")
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
	t.Cleanup(func() { s.shutdownFn(); s.store.Close() })
	return s, local
}

func TestServer_ServerPassthroughRoutingAndNativeBodies(t *testing.T) {
	var multipartBody bytes.Buffer
	mw := multipart.NewWriter(&multipartBody)
	mw.WriteField("model", "small")
	file, _ := mw.CreateFormFile("file", "sample.bin")
	file.Write([]byte{0, 1, 2, 255})
	mw.Close()
	for _, tc := range []struct{ name, method, path, body, contentType, model, upstreamPath string }{
		{"tokenize", "POST", "/vllm/tokenize", `{ "model": "small", "prompt": "hello", "native": [1,2] }`, "application/json", "small", "/tokenize"},
		{"v1 tokenize", "POST", "/vllm/v1/tokenize", `{"prompt":"hello"}`, "application/json", "large", "/v1/tokenize"},
		{"detokenize", "POST", "/vllm/detokenize", `{"model":"small","tokens":[1,2]}`, "application/json", "small", "/detokenize"},
		{"v1 detokenize", "POST", "/vllm/v1/detokenize", `{"tokens":[1,2]}`, "application/json", "large", "/v1/detokenize"},
		{"native catalog", "GET", "/vllm/v1/models", "", "", "large", "/v1/models"},
		{"head health", "HEAD", "/vllm/health", "", "", "large", "/health"},
		{"delete query", "DELETE", "/vllm/native?model=small&raw=a%2Fb", "", "", "small", "/native"},
		{"patch JSON", "PATCH", "/vllm/native", `{"model":"small","custom":true}`, "application/json", "small", "/native"},
		{"put form", "PUT", "/vllm/native", "model=small&native=a%2Fb", "application/x-www-form-urlencoded", "small", "/native"},
		{"multipart", "POST", "/vllm/v1/audio/transcriptions", multipartBody.String(), mw.FormDataContentType(), "small", "/v1/audio/transcriptions"},
		{"alias", "POST", "/vllm/tokenize", `{"model":"large-alias","prompt":"hello"}`, "application/json", "large", "/tokenize"},
		{"model path", "GET", "/vllm/v1/models/small", "", "", "small", "/v1/models/small"},
		{"llamacpp", "POST", "/llamacpp/apply-template", `{"messages":[]}`, "application/json", "llama", "/apply-template"},
		{"opaque bytes", "POST", "/vllm/native", string([]byte{0, 1, 2, 255}), "application/octet-stream", "large", "/native"},
		{"escaped path", "GET", "/vllm/native/a%2Fb?model=small", "", "", "small", "/native/a/b"},
		{"model JSON without type", "POST", "/vllm/tokenize", `{"model":"small","prompt":"hello"}`, "", "small", "/tokenize"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, local := newServerPassthroughTest(t)
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				d, err := swaputil.FetchContext(r, s.cfg)
				if err != nil {
					t.Fatal(err)
				}
				if d.ModelID != tc.model || r.URL.Path != tc.upstreamPath {
					t.Errorf("model=%s path=%s", d.ModelID, r.URL.Path)
				}
				body, _ := io.ReadAll(r.Body)
				if string(body) != tc.body {
					t.Error("native body changed")
				}
				if r.Header.Get("Content-Type") != tc.contentType {
					t.Error("native Content-Type changed")
				}
				if strings.Contains(tc.path, "%2F") && !strings.Contains(r.URL.EscapedPath()+"?"+r.URL.RawQuery, "%2F") {
					t.Error("lost URL escaping")
				}
				w.Header().Set("X-Native", "yes")
				w.WriteHeader(http.StatusAccepted)
				w.Write([]byte("native response"))
			}
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusAccepted || w.Body.String() != "native response" || w.Header().Get("X-Native") != "yes" {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestServer_ServerPassthroughRejectsMisrouting(t *testing.T) {
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/vllm/tokenize", `{"model":"llama"}`, 400},
		{"GET", "/vllm/props?model=llama", "", 400},
		{"GET", "/vllm/v1/models/llama", "", 400},
		{"POST", "/vllm/tokenize", `{"model":"unknown"}`, 404},
		{"POST", "/vllm/tokenize?model=small", `{"model":"large"}`, 400},
		{"GET", "/vllm/props?model=small&model=large", "", 400},
		{"POST", "/vllm/tokenize", `{"model":"small","model":"llama"}`, 400},
		{"POST", "/vllm/tokenize", `{"model":123}`, 400},
		{"POST", "/vllm/tokenize", `{"model":`, 400},
		{"GET", "/explicit/health", "", 400},
	} {
		t.Run(tc.method+tc.path+tc.body, func(t *testing.T) {
			s, local := newServerPassthroughTest(t)
			local.serveHTTP = func(http.ResponseWriter, *http.Request) { t.Error("misrouted request reached lifecycle router") }
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestServer_ServerPassthroughAuthenticationPauseAndManagement(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	s.cfg.RequiredAPIKeys = []string{"client-key"}
	s.routes()
	for _, path := range []string{"/vllm/health", "/vllm/v1/models", "/vllm"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 401 {
			t.Fatal(path, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/vllm/health", nil)
	r.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	s.pause.set(true)
	r = httptest.NewRequest("GET", "/vllm/health", nil)
	r.Header.Set("Authorization", "Bearer client-key")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("pause bypassed", w.Code)
	}
	s.pause.set(false)
	local.serveHTTP = func(http.ResponseWriter, *http.Request) { t.Error("management endpoint reached backend") }
	for _, path := range []string{"/health", "/running", "/v1/models"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer client-key")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestServer_ServerPassthroughSharesGlobalConcurrency(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	s.cfg.GlobalConcurrencyLimit = 1
	s.routes()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/native" {
			close(entered)
			<-release
		}
	}
	go func() {
		defer close(done)
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/vllm/native", nil))
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not start")
	}
	defer func() { close(release); <-done }()
	for _, path := range []string{"/llamacpp/tokenize", "/v1/chat/completions"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"model":"llama"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("%s bypassed shared limit: %d", path, w.Code)
		}
	}
}

func TestServer_ServerPassthroughRedirectAndOptIn(t *testing.T) {
	s, _ := newServerPassthroughTest(t)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/vllm?model=small", nil))
	if w.Code != 308 || w.Header().Get("Location") != "./vllm/?model=small" {
		t.Fatal(w.Code, w.Header())
	}
	for _, path := range []string{"/unconfigured/tokenize", "/tokenize"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("POST", path, strings.NewReader(`{"model":"large"}`)))
		if w.Code != 404 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestServer_ServerPassthroughBodyLimit(t *testing.T) {
	s, _ := newServerPassthroughTest(t)
	s.cfg.MaxRequestBodyMB = 1
	s.routes()
	for _, length := range []int64{-1, 2 << 20} {
		r := httptest.NewRequest("POST", "/vllm/tokenize", strings.NewReader(`{"prompt":"`+strings.Repeat("x", 2<<20)+`"}`))
		r.ContentLength = length
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 413 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}

func TestServer_ServerPassthroughStreamsAndCancels(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	cancelled := make(chan struct{})
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}
	httpServer := httptest.NewServer(s)
	defer httpServer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "POST", httpServer.URL+"/vllm/v1/chat/completions", strings.NewReader(`{"model":"small","stream":true}`))
	r.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatal("stream buffered", line, err)
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not reach backend")
	}
}
