package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/require"
)

func TestServer_PlacementAliasFiltersRemainPerRequest_T02(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test model process uses a POSIX shell")
	}
	installPlacementNvidiaDriver(t, "GPU-11111111-1111-1111-1111-111111111111")
	processScript := filepath.Join(t.TempDir(), "llama-server")
	require.NoError(t, os.WriteFile(processScript, []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o755))
	var mu sync.Mutex
	bodies := make([]map[string]any, 0, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	input := fmt.Sprintf(`startPort: 10000
maxRequestBodyMB: 10
models:
  m:
    cmd: %q
    proxy: %q
    checkEndpoint: none
    placement:
      singleMiB: 8000
    filters:
      setParamsByID:
        alias-a: {temperature: 0.1}
        alias-b: {temperature: 0.9}
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: GPU-11111111-1111-1111-1111-111111111111
              capacityMiB: 24000
        `, processScript, upstream.URL)
	cfg, err := config.LoadConfigFromReader(strings.NewReader(input))
	require.NoError(t, err)
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	logs := logmon.NewGroup(io.Discard, true, true, true)
	s, err := New(cfg, logs, nil, st, BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = s.Shutdown(3 * time.Second)
		_ = st.Close()
	})

	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, alias := range []string{"alias-a", "alias-b"} {
		go func(alias string) {
			<-start
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, alias, alias)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			results <- w
		}(alias)
	}
	close(start)
	for range 2 {
		select {
		case response := <-results:
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent alias request did not complete")
		}
	}
	require.Equal(t, map[string]process.ProcessState{"m": process.StateReady}, s.local.RunningModels(), "aliases must share one canonical process")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, 2)
	got := make(map[string]map[string]any, 2)
	for _, body := range bodies {
		messages := body["messages"].([]any)
		content := messages[0].(map[string]any)["content"].(string)
		got[content] = body
	}
	for alias, temperature := range map[string]float64{"alias-a": 0.1, "alias-b": 0.9} {
		body, ok := got[alias]
		require.True(t, ok, "request body for %s was lost", alias)
		require.Equal(t, temperature, body["temperature"], "request filters crossed between aliases")
	}
}

// TestServer_CapacityProcessLifecycle exercises real subprocesses through server
// dispatch, including preload, model resolution, unload, TTL, and a fresh budget.
func TestServer_CapacityProcessLifecycle(t *testing.T) {
	name := fmt.Sprintf("simple-responder_%s_%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name = "simple-responder.exe"
	}
	binary, err := filepath.Abs(filepath.Join("..", "..", "build", name))
	require.NoError(t, err)
	if _, err := os.Stat(binary); os.IsNotExist(err) {
		t.Skip("run make simple-responder to test real processes")
	}
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	defer st.Close()
	input := fmt.Sprintf(`routing:
  router:
    use: capacity
    settings:
      capacity:
        pools: {ram: 20}
hooks:
  on_startup:
    preload: [a]
profiles:
  test:
    pins: {public: c}
models:
  a:
    cmd: '"%s" -port ${PORT} -silent'
    aliases: [alias-a]
    capacities: {ram: 10}
    evict_cost: 100
  b:
    capacities: {ram: 5}
    evict_cost: 1
    cmd: '"%s" -port ${PORT} -silent'
  c:
    capacities: {ram: 5}
    evict_cost: 1
    cmd: '"%s" -port ${PORT} -silent'
  d:
    capacities: {ram: 10}
    evict_cost: 1
    cmd: '"%s" -port ${PORT} -silent'
    ttl: 1
`, filepath.ToSlash(binary), filepath.ToSlash(binary), filepath.ToSlash(binary), filepath.ToSlash(binary))
	cfg, err := config.LoadConfigFromReader(strings.NewReader(input))
	require.NoError(t, err)
	// Use ephemeral ports rather than depending on fixed ports being available.
	for id, model := range cfg.Models {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port
		require.NoError(t, listener.Close())
		model.Cmd = fmt.Sprintf("%q -port %d -silent", filepath.ToSlash(binary), port)
		model.Proxy = fmt.Sprintf("http://127.0.0.1:%d", port)
		cfg.Models[id] = model
	}
	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	require.IsType(t, &router.Capacity{}, s.local)
	placementRoute := httptest.NewRecorder()
	s.ServeHTTP(placementRoute, httptest.NewRequest(http.MethodGet, "/api/placement", nil))
	require.Equal(t, http.StatusNotFound, placementRoute.Code, "legacy capacity must not expose placement routes")
	// Shutdown before closing the shared test store, including on failure.
	defer s.Shutdown(3 * time.Second)
	s.StartPreload()
	require.Eventually(t, func() bool { return s.local.RunningModels()["a"] == process.StateReady }, 5*time.Second, 10*time.Millisecond)
	request := func(id string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[]}`, id)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	resident := func(ids ...string) {
		t.Helper()
		running := s.local.RunningModels()
		require.Len(t, running, len(ids))
		var total int64
		for _, id := range ids {
			require.Equal(t, process.StateReady, running[id])
			total += cfg.Models[id].Capacities["ram"]
		}
		require.LessOrEqual(t, total, cfg.Routing.Router.Settings.Capacity.Pools["ram"])
	}
	request("b")
	resident("a", "b")
	before := s.local.RunningStatus()["a"].ReadySince
	request("alias-a")
	resident("a", "b")
	_, err = s.setActiveProfile("test")
	require.NoError(t, err)
	request("public")
	resident("a", "b", "c") // Exact fit; nothing is evicted.
	request("d")
	resident("a", "d") // Evict B+C (cost 2), retaining A (cost 100).
	require.Equal(t, before, s.local.RunningStatus()["a"].ReadySince, "retained process must not restart")
	require.Eventually(t, func() bool { _, ok := s.local.RunningModels()["d"]; return !ok }, 4*time.Second, 20*time.Millisecond)
	request("b")
	resident("a", "b")
	s.local.Unload(time.Second, "b")
	resident("a")
	require.NoError(t, s.Shutdown(3*time.Second))
	require.Empty(t, s.local.RunningModels())
	// Reload uses a fresh server; no stale capacity or resident accounting.
	cfg.Routing.Router.Settings.Capacity.Pools["ram"] = 10
	cfg.Hooks.OnStartup.Preload = nil
	s, err = New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	defer s.Shutdown(3 * time.Second)
	request("a")
	request("b")
	resident("b")
}

func TestServer_PreloadDoesNotLaunchOnOfflineGPU(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi and llama-server use POSIX shell scripts")
	}
	const uuid = "GPU-11111111-1111-1111-1111-111111111111"
	dir := t.TempDir()
	probeLog := filepath.Join(dir, "nvidia.log")
	launchLog := filepath.Join(dir, "llama.log")
	nvidia := filepath.Join(dir, "nvidia-smi")
	llama := filepath.Join(dir, "llama-server")
	require.NoError(t, os.WriteFile(nvidia, []byte(fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\necho 'Unknown Error' >&2\nexit 1\n", probeLog)), 0755))
	require.NoError(t, os.WriteFile(llama, []byte(fmt.Sprintf("#!/bin/sh\necho started >> %q\nwhile :; do sleep 1; done\n", launchLog)), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg, err := config.LoadConfigFromReader(strings.NewReader(fmt.Sprintf(`
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: %s
              capacityMiB: 24000
hooks:
  on_startup:
    preload: [m]
models:
  m:
    cmd: llama-server -m /models/m.gguf
    proxy: http://127.0.0.1:50001
    placement:
      singleMiB: 1000
`, uuid)))
	require.NoError(t, err)
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	defer st.Close()
	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	defer s.Shutdown(time.Second)

	preloaded := make(chan swaputil.ModelPreloadedEvent, 1)
	cancel := event.On(func(e swaputil.ModelPreloadedEvent) { preloaded <- e })
	defer cancel()
	placement, ok := s.local.(router.ManualPlacementRouter)
	require.True(t, ok)
	require.Eventually(t, func() bool {
		status, err := placement.PlacementStatus(t.Context())
		return err == nil && len(status.GPUs) == 1 && status.GPUs[0].UnavailableReason != ""
	}, time.Second, 10*time.Millisecond)
	s.StartPreload()
	select {
	case e := <-preloaded:
		t.Fatalf("unavailable GPU preload returned early: %+v", e)
	case <-time.After(250 * time.Millisecond):
	}
	if s.local.RunningModels()["m"] == process.StateReady {
		t.Fatal("preload launched despite unavailable GPU")
	}
	s.Shutdown(time.Second)
	if _, err := os.Stat(launchLog); !os.IsNotExist(err) {
		contents, _ := os.ReadFile(launchLog)
		t.Fatalf("llama-server launched despite offline GPU; log=%s, stat err=%v", contents, err)
	}
	log, err := os.ReadFile(probeLog)
	require.NoError(t, err)
	require.Contains(t, string(log), "--query-gpu=uuid")
	require.Contains(t, string(log), "-i "+uuid)
}
