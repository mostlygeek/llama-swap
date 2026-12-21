package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/stretchr/testify/require"
)

const placementAuthGPU = "GPU-11111111-1111-1111-1111-111111111111"
const placementAuthGPU2 = "GPU-22222222-2222-2222-2222-222222222222"

type placementAuthUpstream struct {
	mu         sync.Mutex
	headers    []http.Header
	launchFile string
}

func (u *placementAuthUpstream) launches() string {
	data, _ := os.ReadFile(u.launchFile)
	return string(data)
}

func (u *placementAuthUpstream) requests() []http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]http.Header, len(u.headers))
	for i, header := range u.headers {
		out[i] = header.Clone()
	}
	return out
}

func newPlacementAuthServer(t *testing.T, authYAML, authFile, grantsYAML string, placement bool) (*Server, *placementAuthUpstream) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("test model process uses a POSIX shell")
	}
	processScript := filepath.Join(t.TempDir(), "llama-server")
	launchFile := filepath.Join(t.TempDir(), "launches.txt")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$CUDA_VISIBLE_DEVICES\" \"$*\" >> %q\nwhile :; do sleep 1; done\n", launchFile)
	require.NoError(t, os.WriteFile(processScript, []byte(script), 0o755))
	upstreamCapture := &placementAuthUpstream{launchFile: launchFile}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
			upstreamCapture.mu.Lock()
			upstreamCapture.headers = append(upstreamCapture.headers, r.Header.Clone())
			upstreamCapture.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	capacity := "pools: {ram: 10000}"
	modelPlacement := "capacities: {ram: 10000}"
	if placement {
		installPlacementNvidiaDriver(t, placementAuthGPU, placementAuthGPU2)
		capacity = fmt.Sprintf("placement:\n          gpus:\n            - {uuid: %s, capacityMiB: 24000}\n            - {uuid: %s, capacityMiB: 24000}", placementAuthGPU, placementAuthGPU2)
		modelPlacement = "placement:\n      singleMiB: 8000\n      maxContextTokens: 4096"
	}
	if authYAML == "authFile" {
		path := filepath.Join(t.TempDir(), "auth.yaml")
		require.NoError(t, os.WriteFile(path, []byte(authFile), 0o600))
		authYAML = fmt.Sprintf("  - use: authFile\n    settings:\n      path: %q", path)
	}
	if grantsYAML != "" {
		grantsYAML = "grants:\n" + grantsYAML
	}
	input := fmt.Sprintf(`startPort: 10000
maxRequestBodyMB: 10
models:
  m:
    cmd: %q
    proxy: %q
    checkEndpoint: none
    %s
routing:
  router:
    use: capacity
    settings:
      capacity:
        %s
auth:
%s
%s`, processScript, upstream.URL, modelPlacement, capacity, authYAML, grantsYAML)
	cfg, err := config.LoadConfigFromReader(strings.NewReader(input))
	require.NoError(t, err)
	if placement {
		require.Equal(t, []config.PlacementGPU{{UUID: placementAuthGPU, CapacityMiB: 24000}, {UUID: placementAuthGPU2, CapacityMiB: 24000}}, cfg.Routing.Router.Settings.Capacity.Placement.GPUs)
	}
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = s.Shutdown(3 * time.Second)
		_ = st.Close()
	})
	return s, upstreamCapture
}

func installPlacementNvidiaDriver(t *testing.T, uuids ...string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	binDir := t.TempDir()
	var script strings.Builder
	script.WriteString("#!/bin/sh\ncase \"$*\" in\n*--query-compute-apps*) exit 0 ;;\n")
	for _, uuid := range uuids {
		fmt.Fprintf(&script, "*'-i %s --query-gpu=uuid,memory.total,memory.used,memory.reserved'*) printf '%s,24576,0,0\\n' ;;\n", uuid, uuid)
	}
	script.WriteString("*--query-gpu=uuid,memory.total,memory.used,memory.reserved*)\n")
	for _, uuid := range uuids {
		fmt.Fprintf(&script, "printf '%s,24576,0,0\\n'\n", uuid)
	}
	script.WriteString(";;\n")
	script.WriteString("*--query-gpu=uuid*)\n")
	for _, uuid := range uuids {
		fmt.Fprintf(&script, "printf '%s\\n'\n", uuid)
	}
	script.WriteString(";;\n*) exit 1 ;;\nesac\n")
	path := filepath.Join(binDir, "nvidia-smi")
	require.NoError(t, os.WriteFile(path, []byte(script.String()), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func placementAuthRequest(key, gpu, contextTokens string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"test"}]}`))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if gpu != "" {
		r.Header.Set("X-Llama-Swap-GPU", gpu)
	}
	if contextTokens != "" {
		r.Header.Set("X-Llama-Swap-Context-Tokens", contextTokens)
	}
	return r
}

func authFileKey(grants ...string) string {
	lines := ""
	for _, item := range grants {
		lines += "      - " + item + "\n"
	}
	return "keys:\n  - name: client\n    key: test-key\n    grants:\n" + lines
}

func TestServer_PlacementHeaderFlagAuthorization(t *testing.T) {
	t.Run("apiKeys can force GPU and both controls are consumed before upstream", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "  - use: apiKeys\n    settings:\n      keys: [test-key]", "", "", true)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "force:"+placementAuthGPU2, "1024"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, process.StateReady, s.local.RunningModels()["m"])
		require.Len(t, upstream.requests(), 1)
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-GPU"))
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-Context-Tokens"))
		var launches string
		require.Eventually(t, func() bool {
			launches = upstream.launches()
			return strings.Contains(launches, placementAuthGPU2+"|") && strings.Contains(launches, "--ctx-size 1024")
		}, time.Second, 10*time.Millisecond)
	})

	t.Run("inference and model without a flag is forbidden before loading", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m"), "", true)
		for _, headers := range []struct {
			gpu, context     string
			duplicateContext bool
		}{
			{gpu: "force:" + placementAuthGPU}, {context: "1024"}, {context: "1024", duplicateContext: true},
		} {
			w := httptest.NewRecorder()
			req := placementAuthRequest("test-key", headers.gpu, headers.context)
			if headers.duplicateContext {
				req.Header.Add("X-Llama-Swap-Context-Tokens", "2048")
			}
			s.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		}
		require.Empty(t, s.local.RunningModels(), "a refused header must not admit or load a model")
		require.Empty(t, upstream.requests())
	})

	t.Run("one empty context value means no override without a context grant", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m"), "", true)
		req := placementAuthRequest("test-key", "", "")
		req.Header.Set("X-Llama-Swap-Context-Tokens", "")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Len(t, upstream.requests(), 1)
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-Context-Tokens"))
	})

	t.Run("granted duplicate context header remains a 400", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m", "allowHeaderFlag: context-tokens"), "", true)
		req := placementAuthRequest("test-key", "", "1024")
		req.Header.Add("X-Llama-Swap-Context-Tokens", "2048")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Empty(t, upstream.requests())
	})

	t.Run("GPU flag grants only GPU override", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m", "allowHeaderFlag: gpu"), "", true)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "force:"+placementAuthGPU, ""))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		before := len(upstream.requests())
		w = httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "", "1024"))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Len(t, upstream.requests(), before)
	})

	t.Run("context flag grants only context override", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m", "allowHeaderFlag: context-tokens"), "", true)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "", "1024"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		before := len(upstream.requests())
		w = httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "force:"+placementAuthGPU, ""))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Len(t, upstream.requests(), before)
	})

	t.Run("keyName grant hook adds GPU flag", func(t *testing.T) {
		hook := "  - use: keyName\n    settings: {names: [client]}\n    grants: [{allowHeaderFlag: gpu}]\n"
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m"), hook, true)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "force:"+placementAuthGPU, ""))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Len(t, upstream.requests(), 1)
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-GPU"))
	})

	t.Run("allow without a credential cannot use placement override", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "  - use: allow", "", "", true)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("", "force:"+placementAuthGPU, ""))
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		require.Empty(t, s.local.RunningModels())
		require.Empty(t, upstream.requests())
	})

	t.Run("legacy strips unauthorized flags without adding a refusal", func(t *testing.T) {
		s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m"), "", false)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, placementAuthRequest("test-key", "force:"+placementAuthGPU, "1024"))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Len(t, upstream.requests(), 1)
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-GPU"))
		require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-Context-Tokens"))
	})
}

func TestServer_PlacementHeaderFlagsAreRemovedBeforePeer(t *testing.T) {
	peer := newStubRouter([]string{"peer-model"}, "peer")
	var forwarded http.Header
	peer.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		forwarded = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}
	s := newTestServerWithConfig(config.Config{RequiredAPIKeys: []string{"test-key"}}, newStubRouter(nil, ""), peer)
	t.Cleanup(func() { _ = s.store.Close() })
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"peer-model","messages":[]}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer test-key")
	r.Header.Set("X-Llama-Swap-GPU", "force:"+placementAuthGPU)
	r.Header.Set("X-Llama-Swap-Context-Tokens", "1024")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Empty(t, forwarded.Values("X-Llama-Swap-GPU"))
	require.Empty(t, forwarded.Values("X-Llama-Swap-Context-Tokens"))
}

func TestServer_PlacementOverridesOnUpstreamPassthrough(t *testing.T) {
	s, upstream := newPlacementAuthServer(t, "authFile", authFileKey("inference", "model: m", "upstream", "allowHeaderFlag: gpu", "allowHeaderFlag: context-tokens"), "", true)
	r := placementAuthRequest("test-key", "force:"+placementAuthGPU2, "1024")
	r.URL.Path = "/upstream/m/v1/chat/completions"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Eventually(t, func() bool {
		return strings.Contains(upstream.launches(), placementAuthGPU2+"|") && strings.Contains(upstream.launches(), "--ctx-size 1024")
	}, time.Second, 10*time.Millisecond)
	require.Len(t, upstream.requests(), 1)
	require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-GPU"))
	require.Empty(t, upstream.requests()[0].Values("X-Llama-Swap-Context-Tokens"))
}
