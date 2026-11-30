package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
)

func TestServer_ServerPassthroughUsesManagedLifecycle(t *testing.T) {
	name := fmt.Sprintf("simple-responder_%s_%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name = "simple-responder.exe"
	}
	responder := filepath.Join("..", "..", "build", name)
	if _, err := os.Stat(responder); err != nil {
		t.Skip("build simple-responder to exercise managed lifecycle")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(200)
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"large","owned_by":"vllm","max_model_len":4096},{"id":"small","owned_by":"vllm","max_model_len":4096}]}`)
		case "/tokenize", "/v1/detokenize":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"native":true,"model":"engine","text":"engine"}`)
		case "/v1/chat/completions":
			var req struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "engine" {
				http.Error(w, "unexpected upstream model", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"model\":\"engine\",\"choices\":[{\"delta\":{\"content\":\"engine\"}}]}\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	yaml := fmt.Sprintf(`
models:
  large:
    cmd: "%s -port 0 -silent"
    proxy: %s
    useModelName: engine
    serverPassthroughPrefix: "vllm:default"
  small:
    cmd: "%s -port 0 -silent"
    proxy: %s
    useModelName: engine
    serverPassthroughPrefix: vllm
profiles:
  work:
    pins:
      public-name: small
`, filepath.ToSlash(responder), upstream.URL, filepath.ToSlash(responder), upstream.URL)
	cfg, err := config.LoadConfigFromReader(strings.NewReader(yaml))
	if err != nil {
		t.Fatal(err)
	}
	logs := logmon.NewGroup(io.Discard, true, true, true)
	local, err := router.NewGroup(cfg, logs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Shutdown(3 * time.Second) })
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
	t.Cleanup(func() { s.shutdownFn(); s.store.Close() })
	if _, err := s.setActiveProfile("work"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, body, id, response string }{
		{"/vllm/tokenize", `{"model":"public-name","prompt":"hello"}`, "small", `{"native":true,"model":"public-name","text":"engine"}`},
		{"/vllm/v1/chat/completions", `{"model":"public-name","stream":true}`, "small",
			"data: {\"model\":\"public-name\",\"choices\":[{\"delta\":{\"content\":\"engine\"}}]}\n\ndata: [DONE]\n\n"},
		{"/vllm/v1/detokenize", `{"tokens":[1]}`, "large", `{"native":true,"model":"large","text":"engine"}`},
	} {
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.String() != tc.response {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		running := local.RunningModels()
		if running[tc.id] != process.StateReady || len(running) != 1 {
			t.Fatalf("expected only %s ready, got %v", tc.id, running)
		}
	}
}
