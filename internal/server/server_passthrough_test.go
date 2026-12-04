package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/require"
)

const serverPassthroughFixture = `
models:
  large:
    cmd: echo test
    proxy: http://localhost:1
    aliases: [large-alias]
    useModelName: upstream-model
    filters:
      stripParams: temperature
    capabilities:
      context: 8192
      tools: true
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
    aliases: [explicit-alias]
    serverPassthroughPrefix: explicit
  hidden:
    cmd: echo test
    proxy: http://localhost:5
    serverPassthroughPrefix: vllm
    unlisted: true
  unscoped:
    cmd: echo test
    proxy: http://localhost:6
peers:
  remote:
    proxy: http://localhost:7
    models: [remote-model]
selectors:
  preferred:
    strategy: pin
    targets: [large-alias]
  cross-prefix:
    strategy: pin
    targets: [llama]
profiles:
  test:
    pins:
      public: preferred
      small: large-alias
      llama: large
      disabled: ~
      foreign: cross-prefix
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
		{"head health", "HEAD", "/vllm/health", "", "", "large", "/health"},
		{"delete query", "DELETE", "/vllm/native?model=small&raw=a%2Fb", "", "", "small", "/native"},
		{"patch JSON", "PATCH", "/vllm/native", `{"model":"small","custom":true}`, "application/json", "small", "/native"},
		{"put form", "PUT", "/vllm/native", "model=small&native=a%2Fb", "application/x-www-form-urlencoded", "small", "/native"},
		{"multipart", "POST", "/vllm/native", multipartBody.String(), mw.FormDataContentType(), "small", "/native"},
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

func TestServer_ServerPassthroughCatalogUsesRouterModels(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	s.cfg.IncludeAliasesInList = true
	s.activeProfile = "test"
	s.routes()
	local.serveHTTP = func(http.ResponseWriter, *http.Request) {
		t.Fatal("listing dispatched to a managed model")
	}
	list := func(path string) map[string]modelRecord {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		require.Equal(t, 200, w.Code, w.Body.String())
		var listing struct {
			Data []modelRecord
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listing))
		models := make(map[string]modelRecord)
		for _, record := range listing.Data {
			record.Created = 0
			models[record.ID] = record
		}
		return models
	}
	root := list("/v1/models")
	require.Contains(t, root, "remote/remote-model")
	require.Contains(t, root, "preferred")
	require.Contains(t, root, "public")
	require.Contains(t, root, "unscoped")
	require.Equal(t, map[string]modelRecord{
		"large": root["large"], "large-alias": root["large-alias"], "small": root["small"],
	}, list("/vllm/v1/models"))
	require.Equal(t, 8192, root["large-alias"].ContextLength)
	require.Equal(t, true, root["large-alias"].Capabilities["function_calling"])
	require.Equal(t, map[string]modelRecord{"llama": root["llama"]}, list("/llamacpp/models"))
	require.Equal(t, map[string]modelRecord{
		"explicit": root["explicit"], "explicit-alias": root["explicit-alias"],
	}, list("/explicit/v1/models"))
}

func TestServer_ServerPassthroughRewritesNativeModelName(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	large := s.cfg.Models["large"]
	large.UseModelName = "backend/upstream-model"
	s.cfg.Models["large"] = large
	for _, tc := range []struct {
		method, path, contentType, body, name, id, target, forwarded string
	}{
		{"POST", "/vllm/tokenize", "application/json",
			`{ "model" : "large-alias", "native": {"model":"literal"} }`, "large-alias", "large", "/tokenize",
			`{ "model" : "backend/upstream-model", "native": {"model":"literal"} }`},
		{"GET", "/vllm/native?x=a%2Fb&model=large-alias&y=c+d", "", "", "large-alias", "large",
			"/native?x=a%2Fb&model=backend%2Fupstream-model&y=c+d", ""},
		{"GET", "/vllm/v1/models/large?model=large", "", "", "large", "large",
			"/v1/models/backend%2Fupstream-model?model=backend%2Fupstream-model", ""},
		{"PATCH", "/vllm/native", "application/x-www-form-urlencoded", "model=large-alias&x=a%2Fb", "large-alias", "large",
			"/native", "model=backend%2Fupstream-model&x=a%2Fb"},
		{"POST", "/explicit/tokenize", "", `{"model":"explicit-alias"}`, "explicit-alias", "explicit",
			"/tokenize", `{"model":"explicit"}`},
		{"POST", "/explicit/v1/chat/completions", "application/json", `{"model":"explicit-alias"}`, "explicit-alias", "explicit",
			"/v1/chat/completions", `{"model":"explicit"}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				ctx, err := swaputil.FetchContext(r, s.cfg)
				require.NoError(t, err)
				require.Equal(t, tc.name, ctx.Model)
				require.Equal(t, tc.id, ctx.ModelID)
				require.Equal(t, tc.target, r.URL.RequestURI())
				require.Equal(t, tc.contentType, r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, tc.forwarded, string(body))
				require.Equal(t, int64(len(body)), r.ContentLength)
				w.WriteHeader(http.StatusNoContent)
			}
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
		})
	}

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	require.NoError(t, form.WriteField("model", "large-alias"))
	file, err := form.CreateFormFile("native_upload", "fixture.bin")
	require.NoError(t, err)
	_, err = file.Write([]byte{0, 1, 255})
	require.NoError(t, err)
	require.NoError(t, form.Close())
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, form.FormDataContentType(), r.Header.Get("Content-Type"))
		require.NoError(t, r.ParseMultipartForm(1024))
		defer r.MultipartForm.RemoveAll()
		require.Equal(t, "backend/upstream-model", r.FormValue("model"))
		file, header, err := r.FormFile("native_upload")
		require.NoError(t, err)
		defer file.Close()
		require.Equal(t, "fixture.bin", header.Filename)
		data, err := io.ReadAll(file)
		require.NoError(t, err)
		require.Equal(t, []byte{0, 1, 255}, data)
		w.WriteHeader(http.StatusNoContent)
	}
	r := httptest.NewRequest("PUT", "/vllm/native", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
}

func TestServer_ServerPassthroughUsesStandardModelPipeline(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	s.activeProfile = "test"
	requests := 0
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		requests++
		ctx, err := swaputil.FetchContext(r, s.cfg)
		require.NoError(t, err)
		require.Equal(t, "large", ctx.ModelID)
		switch r.URL.Path {
		case "/v1/chat/completions":
			var payload map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			require.Equal(t, "upstream-model", payload["model"])
			require.NotContains(t, payload, "temperature")
		case "/v1/audio/transcriptions":
			require.NoError(t, r.ParseMultipartForm(1024))
			defer r.MultipartForm.RemoveAll()
			require.Equal(t, "upstream-model", r.FormValue("model"))
			file, _, err := r.FormFile("file")
			require.NoError(t, err)
			defer file.Close()
			body, err := io.ReadAll(file)
			require.NoError(t, err)
			require.Equal(t, "audio", string(body))
		default:
			t.Fatalf("unexpected upstream path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}
	for _, tc := range []struct {
		model string
		code  int
	}{
		{"large-alias", 200},
		{"public", 200},
		{"llama", 400}, // The active profile would otherwise rewrite it to large.
		{"cross-prefix", 400},
		{"remote/remote-model", 400},
		{"missing", 404},
	} {
		r := httptest.NewRequest("POST", "/vllm/v1/chat/completions",
			strings.NewReader(`{"model":"`+tc.model+`","temperature":0.7}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		require.Equal(t, tc.code, w.Code, "%s: %s", tc.model, w.Body.String())
	}
	var body bytes.Buffer
	multipartBody := multipart.NewWriter(&body)
	require.NoError(t, multipartBody.WriteField("model", "large-alias"))
	file, err := multipartBody.CreateFormFile("file", "sample.bin")
	require.NoError(t, err)
	_, err = io.WriteString(file, "audio")
	require.NoError(t, err)
	require.NoError(t, multipartBody.Close())
	r := httptest.NewRequest("POST", "/vllm/v1/audio/transcriptions", &body)
	r.Header.Set("Content-Type", multipartBody.FormDataContentType())
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, 3, requests)
}

func TestServer_ServerPassthroughUsesProfilePinsAcrossNativeRoutes(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	_, err := s.setActiveProfile("test")
	require.NoError(t, err)
	for _, tc := range []struct {
		method, path, body, contentType, wirePath, wireBody string
		status                                              int
	}{
		{"POST", "/vllm/tokenize", `{"model":"small","text":"small"}`, "application/json", "/tokenize", `{"model":"upstream-model","text":"small"}`, 200},
		{"PUT", "/vllm/custom?model=public", "model=public&x=public", "application/x-www-form-urlencoded", "/custom?model=upstream-model", "model=upstream-model&x=public", 200},
		{"GET", "/vllm/v1/models/small", "", "", "/v1/models/upstream-model", "", 200},
		{"GET", "/vllm/custom", "", "", "/custom", "", 200},
		{"GET", "/vllm/custom?model=llama", "", "", "", "", 400},
		{"GET", "/vllm/custom?model=foreign", "", "", "", "", 400},
		{"GET", "/vllm/custom?model=disabled", "", "", "", "", 404},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, 200, tc.status, "unexpected backend request")
				data, err := swaputil.FetchContext(r, s.cfg)
				require.NoError(t, err)
				require.Equal(t, "large", data.ModelID)
				require.Equal(t, tc.wirePath, r.URL.RequestURI())
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Equal(t, tc.wireBody, string(body))
				w.WriteHeader(http.StatusOK)
			}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
		})
	}
}

func TestServer_ServerPassthroughPropsRespectsAutoload(t *testing.T) {
	s, local := newServerPassthroughTest(t)
	local.serveHTTP = func(http.ResponseWriter, *http.Request) {
		t.Fatal("autoload=false dispatched to an unloaded model")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/llamacpp/props?autoload=false", nil))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())

	local.running = map[string]process.ProcessState{"llama": process.StateReady}
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		ctx, err := swaputil.FetchContext(r, s.cfg)
		require.NoError(t, err)
		require.Equal(t, "llama", ctx.ModelID)
		require.Equal(t, "/props?autoload=false", r.URL.RequestURI())
		w.WriteHeader(http.StatusNoContent)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/llamacpp/props?autoload=false", nil))
	require.Equal(t, http.StatusNoContent, w.Code)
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
