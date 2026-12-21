package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func TestConfigureTailcatListener_RequiresModels(t *testing.T) {
	cfg := config.Config{}
	err := configureTailcatListener(&cfg, "/path/to/server.private.json")
	require.ErrorContains(t, err, "tailcat.models")

	cfg.Tailcat = &config.TailcatConfig{}
	err = configureTailcatListener(&cfg, "/path/to/server.private.json")
	require.ErrorContains(t, err, "tailcat.models")

	cfg.Tailcat.Models = []string{"model"}
	require.NoError(t, configureTailcatListener(&cfg, "/path/to/server.private.json"))
	assert.True(t, cfg.TailcatEnabled())
}

func TestConfigReloadDeduplicatesManagerSaveAndWatcher(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("models: {}\n"), 0o600))
	initial, err := hashConfigSources(configPath, "")
	require.NoError(t, err)
	var tracker reloadHashTracker
	tracker.markApplied(initial)
	reloads := 0

	require.NoError(t, os.WriteFile(configPath, []byte("models: {}\nstartPort: 5801\n"), 0o600))
	saved, err := hashConfigSources(configPath, "")
	require.NoError(t, err)
	reload := func(hash [32]byte, force bool) {
		if !force && !tracker.needsReload(hash) {
			return
		}
		reloads++
		tracker.markApplied(hash)
	}
	reload(saved, true)
	reload(saved, false)

	require.Equal(t, 1, reloads)
}

func TestReloadDrainWaitsForSlowUpstreamBeforeReplacingServer(t *testing.T) {
	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	defer func() {
		select {
		case <-releaseOld:
		default:
			close(releaseOld)
		}
	}()
	oldUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(oldStarted)
		<-releaseOld
		_, _ = io.WriteString(w, "old")
	}))
	defer oldUpstream.Close()
	newUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "new")
	}))
	defer newUpstream.Close()

	gate := newRequestDrainGate()
	var activeMu sync.RWMutex
	active := oldUpstream
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release, err := gate.enter(r.Context())
		if err != nil {
			http.Error(w, "request cancelled", http.StatusServiceUnavailable)
			return
		}
		defer release()
		activeMu.RLock()
		upstream := active
		activeMu.RUnlock()
		resp, err := upstream.Client().Get(upstream.URL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	})

	oldResponse := httptest.NewRecorder()
	oldRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	oldDone := make(chan struct{})
	go func() {
		dispatch.ServeHTTP(oldResponse, oldRequest)
		close(oldDone)
	}()
	<-oldStarted

	drainDone := make(chan bool, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		drainDone <- gate.beginDrain(ctx)
	}()
	deadline := time.Now().Add(time.Second)
	for {
		gate.mu.Lock()
		draining := gate.draining
		gate.mu.Unlock()
		if draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reload drain did not start")
		}
		time.Sleep(time.Millisecond)
	}

	newResponse := httptest.NewRecorder()
	newRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	newDone := make(chan struct{})
	go func() {
		dispatch.ServeHTTP(newResponse, newRequest)
		close(newDone)
	}()
	select {
	case <-newDone:
		t.Fatal("new request was dispatched before the old upstream drained")
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseOld)
	select {
	case <-oldDone:
	case <-time.After(time.Second):
		t.Fatal("old request did not finish")
	}
	require.True(t, <-drainDone)
	activeMu.Lock()
	active = newUpstream
	activeMu.Unlock()
	gate.endDrain()
	select {
	case <-newDone:
	case <-time.After(time.Second):
		t.Fatal("new request did not resume after server replacement")
	}
	assert.Equal(t, "old", oldResponse.Body.String())
	assert.Equal(t, "new", newResponse.Body.String())
}

func TestConfigureTailcatListener_DisabledWithoutFlag(t *testing.T) {
	cfg := config.Config{}
	require.NoError(t, configureTailcatListener(&cfg, ""))
	assert.False(t, cfg.TailcatEnabled())
}

func TestLoadTailcatListenerKey_InvalidFile(t *testing.T) {
	_, err := loadTailcatListenerKey(filepath.Join(t.TempDir(), "missing.private.json"), true)
	require.ErrorContains(t, err, "-listen-tailcat")
}

func TestRunValidate_ValidConfig(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
models:
  model1:
    cmd: server --port ${PORT}
    proxy: http://localhost:8080
`), 0644))

	var buf strings.Builder
	code := runValidate(configPath, "", &buf)

	assert.Equal(t, 0, code)
	assert.NotEmpty(t, buf.String())
	assert.Contains(t, buf.String(), "config is valid")
}

func TestRunValidate_BrokenConfig(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
models:
  model1:
    cmd: server --port ${PORT} ${UNKNOWN_MACRO}
    proxy: http://localhost:8080
`), 0644))

	var buf strings.Builder
	code := runValidate(configPath, "", &buf)

	assert.Equal(t, 1, code)
	assert.NotEmpty(t, buf.String())
	assert.Contains(t, buf.String(), "failed")
}

func TestRunValidate_AcceptsFullGPUPlacementCommand(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: GPU-11111111-1111-1111-1111-111111111111
              capacityMiB: 24000
              marginMiB: 1000
models:
  model1:
    cmd: llama-server --ngl 99
    proxy: http://localhost:8080
    placement:
      singleMiB: 20000
`), 0644))

	var buf strings.Builder
	code := runValidate(configPath, "", &buf)
	assert.Equal(t, 0, code, buf.String())
}

func TestRunValidate_PlacementCommandFixture17Styles(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	commands := []string{
		"llama-server -ngl 99", "llama-server --gpu-layers 99", "llama-server --n-gpu-layers 99",
		"llama-server -ngl=all", "llama-server --gpu-layers=auto", "llama-server --n-gpu-layers=all",
		"llama-server -ot '^token_embd[.]weight$=CUDA0'",
		"llama-server -ot '^token_embd[.]weight$=CUDA0,^token_types[.]weight$=CUDA0'",
		"llama-server -ngl 99 --spec-type draft-mtp",
		"llama-server -ngl 99 -c 393216", "llama-server --gpu-layers 120 -c 65536",
		"llama-server --n-gpu-layers auto --spec-type=draft-mtp",
		"llama-server -ngl 99 -ot '^token_embd[.]weight$=CUDA1'",
		"llama-server --gpu-layers all --ctx-size 32768",
		"llama-server --split-mode layer -np 2 -c 393216 -ctk q8_0 -ctv q8_0 --spec-type draft-mtp",
		"sd-server --model /models/a.safetensors", "sd-server --model /models/b.safetensors",
		"env FOO=bar ace-server --model /models/a.gguf",
	}
	var b strings.Builder
	b.WriteString("routing:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        placement:\n          gpus:\n")
	for _, uuid := range []string{"GPU-11111111-1111-1111-1111-111111111111", "GPU-22222222-2222-2222-2222-222222222222"} {
		b.WriteString("            - uuid: " + uuid + "\n              capacityMiB: 24000\n              marginMiB: 1000\n")
	}
	b.WriteString("models:\n")
	for i, cmd := range commands {
		if i == 14 {
			fmt.Fprintf(&b, "  model%d:\n    cmd: %q\n    proxy: http://localhost:%d\n    placement:\n      splitMiB:\n        GPU-11111111-1111-1111-1111-111111111111: 12000\n        GPU-22222222-2222-2222-2222-222222222222: 12000\n", i, cmd, 8000+i)
		} else {
			fmt.Fprintf(&b, "  model%d:\n    cmd: %q\n    proxy: http://localhost:%d\n    placement:\n      singleMiB: 1000\n", i, cmd, 8000+i)
		}
	}
	require.NoError(t, os.WriteFile(configPath, []byte(b.String()), 0644))
	var out strings.Builder
	assert.Equal(t, 0, runValidate(configPath, "", &out), out.String())
}

func TestRunValidate_RejectsInvalidPlacementReplicaCommand(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	content := "routing:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        placement:\n          gpus:\n            - uuid: GPU-11111111-1111-1111-1111-111111111111\n              capacityMiB: 24000\n              marginMiB: 1000\n            - uuid: GPU-22222222-2222-2222-2222-222222222222\n              capacityMiB: 24000\n              marginMiB: 1000\nmodels:\n  model1:\n    cmd: llama-server --port 5800 --port 5801\n    proxy: http://localhost:5800\n    placement:\n      singleMiB: 20000\n      maxReplicas: 2\n"
	require.NoError(t, os.WriteFile(configPath, []byte(content), 0644))
	var buf strings.Builder
	assert.Equal(t, 1, runValidate(configPath, "", &buf))
	assert.Contains(t, buf.String(), "replica")
}

func TestRunValidate_ConfigDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yml"), []byte(`
models:
  model1:
    cmd: server --port ${PORT}
    proxy: http://localhost:8080
`), 0644))

	var buf strings.Builder
	code := runValidate("", dir, &buf)

	assert.Equal(t, 0, code)
	assert.NotEmpty(t, buf.String())
	assert.Contains(t, buf.String(), "config is valid")
}

// TestRunValidate_AuthFile pins that -validate reads an authFile the config
// uses, as startup does, so a file llama-swap would refuse to start with fails
// validation too. A valid one keeps the usual one-line output.
func TestRunValidate_AuthFile(t *testing.T) {
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.yaml")
	configPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
auth:
  - use: authFile
    settings:
      path: `+authPath+`
models:
  model1:
    cmd: server --port ${PORT}
    proxy: http://localhost:8080
`), 0644))

	for name, c := range map[string]struct{ file, want string }{
		"missing file":  {"", "auth[0] (authFile): auth file:"},
		"invalid YAML":  {"keys: [\n", "auth[0] (authFile): auth file"},
		"unknown grant": {"keys:\n  - {name: a, key: k, grants: [admin]}\n", "unknown grant"},
		"bad hash":      {"keys:\n  - {name: a, key: \"sha256:abc\", grants: [operator]}\n", "SHA-256 in hex, 64 digits"},
	} {
		t.Run(name, func(t *testing.T) {
			os.Remove(authPath)
			if c.file != "" {
				require.NoError(t, os.WriteFile(authPath, []byte(c.file), 0600))
			}
			var buf strings.Builder
			assert.Equal(t, 1, runValidate(configPath, "", &buf))
			assert.Contains(t, buf.String(), "config validation failed")
			assert.Contains(t, buf.String(), c.want)
		})
	}

	require.NoError(t, os.WriteFile(authPath, []byte("keys:\n  - {name: a, key: k, grants: [operator]}\n"), 0600))
	var buf strings.Builder
	assert.Equal(t, 0, runValidate(configPath, "", &buf))
	assert.Equal(t, "config is valid: 1 model(s), 0 peer(s)\n", buf.String())
}

func TestServeUnixHTTP_SocketLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses Unix filesystem socket semantics")
	}
	// t.TempDir includes the test name and can exceed the socket path limit on macOS.
	dir, err := os.MkdirTemp("", "ls-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "http.sock")
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	done := make(chan error, 1)
	go func() { done <- serveUnixHTTP(srv, path, "", "") }()
	t.Cleanup(func() { srv.Close() })

	client := &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}},
	}
	t.Cleanup(client.CloseIdleConnections)
	require.Eventually(t, func() bool {
		resp, err := client.Get("http://localhost/")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusNoContent
	}, 5*time.Second, 10*time.Millisecond)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())

	require.Error(t, serveUnixHTTP(&http.Server{}, path, "", ""))
	require.NoError(t, srv.Shutdown(t.Context()))
	require.ErrorIs(t, <-done, http.ErrServerClosed)
	assert.NoFileExists(t, path)

	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	require.Error(t, serveUnixHTTP(&http.Server{}, path, "", ""))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(data))
	require.NoError(t, os.Remove(path))

	for _, tc := range []struct{ name, cert, key string }{
		{"missing files", "missing.crt", "missing.key"},
		{"certificate only", "missing.crt", ""},
		{"key only", "", "missing.key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &http.Server{}
			// Bound the test if an incomplete TLS configuration starts an HTTP server.
			timeout := time.AfterFunc(5*time.Second, func() { srv.Close() })
			defer timeout.Stop()
			var fileErr *os.PathError
			require.ErrorAs(t, serveUnixHTTP(srv, path, tc.cert, tc.key), &fileErr)
			assert.NoFileExists(t, path)
		})
	}
}

func TestServeUnixHTTP_RequiresAbsolutePath(t *testing.T) {
	require.ErrorContains(t, serveUnixHTTP(&http.Server{}, "relative.sock", "", ""), "absolute")
}

func TestListenURL(t *testing.T) {
	tests := []struct {
		scheme, addr, want string
	}{
		{"http", ":8080", "http://localhost:8080"},
		{"https", ":8443", "https://localhost:8443"},
		{"http", "127.0.0.1:8080", "http://127.0.0.1:8080"},
		{"http", "0.0.0.0:9292", "http://0.0.0.0:9292"},
		{"http", "[::1]:8080", "http://[::1]:8080"},
		{"http", "example.com", "http://example.com"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, listenURL(tt.scheme, tt.addr), "addr %q", tt.addr)
	}
}

type fakeReloadServer struct {
	onShutdown func()
	onPreload  func()
}

func (f *fakeReloadServer) Shutdown(_ time.Duration) error {
	if f.onShutdown != nil {
		f.onShutdown()
	}
	return nil
}

func (f *fakeReloadServer) StartPreload() {
	if f.onPreload != nil {
		f.onPreload()
	}
}

type fakeCloser struct {
	onClose func()
}

func (f *fakeCloser) Close() error {
	if f.onClose != nil {
		f.onClose()
	}
	return nil
}

func TestFinalizeReload_ShutsDownOldBeforePreloadingNew(t *testing.T) {
	var mu sync.Mutex
	var steps []string
	record := func(step string) {
		mu.Lock()
		steps = append(steps, step)
		mu.Unlock()
	}

	oldSrv := &fakeReloadServer{
		onShutdown: func() {
			record("old.shutdown.start")
			time.Sleep(30 * time.Millisecond)
			record("old.shutdown.end")
		},
	}
	oldStore := &fakeCloser{
		onClose: func() { record("old.store.close") },
	}
	newSrv := &fakeReloadServer{
		onPreload: func() { record("new.preload.start") },
	}

	finalizeReload(oldSrv, newSrv, oldStore, time.Second, nil, func() { record("manager.retired") })

	assert.Equal(t, []string{
		"old.shutdown.start",
		"old.shutdown.end",
		"manager.retired",
		"old.store.close",
		"new.preload.start",
	}, steps)
}

// TestFinalizeReload_SlowStoppingUpstreamHelper is invoked as a subprocess by
// TestFinalizeReload_PreloadWaitsForSlowStoppingUpstreamPort to mimic a model
// server that holds its TCP port briefly after receiving SIGTERM.
func TestFinalizeReload_SlowStoppingUpstreamHelper(t *testing.T) {
	port := os.Getenv("LLAMA_SWAP_TEST_SLOW_PORT")
	if port == "" {
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		time.Sleep(300 * time.Millisecond)
		_ = ln.Close()
		os.Exit(0)
	}()

	_ = srv.Serve(ln)
	os.Exit(0)
}

// TestFinalizeReload_PreloadWaitsForSlowStoppingUpstreamPort reproduces #1495:
// a preloaded model whose old process takes a moment to release its port must
// still preload cleanly on the replacement server after reload.
func TestFinalizeReload_PreloadWaitsForSlowStoppingUpstreamPort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on SIGTERM grace delay before port release")
	}

	// Reserve a free loopback port, then close it so the upstream can bind it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	testBin, err := os.Executable()
	require.NoError(t, err)

	cmdStr := fmt.Sprintf("%q -test.run=^TestFinalizeReload_SlowStoppingUpstreamHelper$", testBin)
	yamlCfg := fmt.Sprintf(`
hooks:
  on_startup:
    preload: [web]
models:
  web:
    cmd: %q
    env:
      - LLAMA_SWAP_TEST_SLOW_PORT=%s
    proxy: http://127.0.0.1:%d
    checkEndpoint: /
`, cmdStr, strconv.Itoa(port), port)

	cfg, err := config.LoadConfigFromReader(strings.NewReader(yamlCfg))
	require.NoError(t, err)

	st, err := sqlite.New("", "")
	require.NoError(t, err)
	defer st.Close()

	logs := logmon.NewGroup(io.Discard, true, true, true)
	preloaded := make(chan swaputil.ModelPreloadedEvent, 4)
	cancel := event.On(func(e swaputil.ModelPreloadedEvent) { preloaded <- e })
	defer cancel()

	waitPreload := func(label string) {
		t.Helper()
		select {
		case e := <-preloaded:
			require.Equal(t, "web", e.ModelName, label)
			require.True(t, e.Success, "%s: expected preload success", label)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: timed out waiting for preload event", label)
		}
	}

	oldSrv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	defer oldSrv.Shutdown(5 * time.Second)
	oldSrv.StartPreload()
	waitPreload("initial startup")

	newSrv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil, nil, nil)
	require.NoError(t, err)
	defer newSrv.Shutdown(5 * time.Second)

	finalizeReload(oldSrv, newSrv, nil, 5*time.Second, logs.ProxyLogs, nil)
	waitPreload("post-reload")
}
