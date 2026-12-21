package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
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
		if got := listenURL(tt.scheme, tt.addr); got != tt.want {
			t.Errorf("listenURL(%q, %q) = %q, want %q", tt.scheme, tt.addr, got, tt.want)
		}
	}
}

func writePrintConfigFixture(t *testing.T) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
startPort: 9100
macros:
  kv: --cache-type-k q4_0
models:
  zeta:
    cmd: zeta-server --port ${PORT} ${kv}
    env:
      - HF_TOKEN=supersecretvalue
  alpha:
    cmd: alpha-server --port ${PORT}
`), 0644))
	return configPath
}

func TestRunPrintConfig_ExpandsMacrosAndPorts(t *testing.T) {
	for _, path := range []string{".", ""} {
		t.Run("path="+path, func(t *testing.T) {
			var buf strings.Builder
			code := runPrintConfig(writePrintConfigFixture(t), "", path, &buf)

			assert.Equal(t, 0, code)
			out := buf.String()
			// Ports follow model-ID order, so alpha gets startPort even
			// though zeta comes first in the file.
			assert.Contains(t, out, "alpha-server --port 9100")
			assert.Contains(t, out, "zeta-server --port 9101 --cache-type-k q4_0")
			assert.NotContains(t, out, "${kv}")
			assert.NotContains(t, out, "${PORT}")
		})
	}
}

func TestRunPrintConfig_Subtree(t *testing.T) {
	for _, path := range []string{"models.zeta", ".models.zeta"} {
		t.Run(path, func(t *testing.T) {
			var buf strings.Builder
			code := runPrintConfig(writePrintConfigFixture(t), "", path, &buf)

			assert.Equal(t, 0, code)
			assert.Contains(t, buf.String(), "zeta-server --port 9101")
			assert.NotContains(t, buf.String(), "alpha-server")
		})
	}
}

func TestRunPrintConfig_UnknownPath(t *testing.T) {
	var buf strings.Builder
	code := runPrintConfig(writePrintConfigFixture(t), "", "models.nope", &buf)

	assert.Equal(t, 1, code)
	assert.Contains(t, buf.String(), "not found")
	assert.Contains(t, buf.String(), "models")
}

func TestRunPrintConfig_RedactsSecrets(t *testing.T) {
	var buf strings.Builder
	code := runPrintConfig(writePrintConfigFixture(t), "", ".", &buf)

	assert.Equal(t, 0, code)
	assert.Contains(t, buf.String(), "HF_TOKEN")
	assert.NotContains(t, buf.String(), "supersecretvalue")
}

func TestRunPrintConfig_RedactsSelectedSecretPath(t *testing.T) {
	var buf strings.Builder
	code := runPrintConfig(writePrintConfigFixture(t), "", "models.zeta.env", &buf)

	assert.Equal(t, 0, code)
	assert.Contains(t, buf.String(), "HF_TOKEN")
	assert.NotContains(t, buf.String(), "supersecretvalue")
}

func TestRunPrintConfig_OmitsMacroDeclarations(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
macros:
  k: plain-global-secret
models:
  m1:
    macros:
      lk: plain-local-secret
    cmd: server --port ${PORT} --api-key ${k} --other-key ${lk}
`), 0644))

	var buf strings.Builder
	code := runPrintConfig(configPath, "", ".", &buf)

	assert.Equal(t, 0, code)
	out := buf.String()
	assert.Contains(t, out, "server --port")
	assert.NotContains(t, out, "plain-global-secret")
	assert.NotContains(t, out, "plain-local-secret")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestRunPrintConfig_WriteError(t *testing.T) {
	code := runPrintConfig(writePrintConfigFixture(t), "", ".", failingWriter{})

	assert.Equal(t, 1, code)
}

func TestRunPrintConfig_KeepsPIDInCmdStop(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
models:
  model1:
    cmd: server --port ${PORT}
    cmdStop: stopper --pid ${PID}
`), 0644))

	var buf strings.Builder
	code := runPrintConfig(configPath, "", "models.model1", &buf)

	assert.Equal(t, 0, code)
	assert.Contains(t, buf.String(), "stopper --pid ${PID}")
}

func TestRunPrintConfig_ConfigDir(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yml"), []byte(`
models:
  dirmodel:
    cmd: server --port ${PORT}
`), 0644))

	var buf strings.Builder
	code := runPrintConfig("", dir, "models", &buf)

	assert.Equal(t, 0, code)
	assert.Contains(t, buf.String(), "dirmodel")
}

func TestRunPrintConfig_BrokenConfig(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
models:
  model1:
    cmd: server --port ${PORT} ${UNKNOWN_MACRO}
`), 0644))

	var buf strings.Builder
	code := runPrintConfig(configPath, "", ".", &buf)

	assert.Equal(t, 1, code)
	assert.Contains(t, buf.String(), "failed to load config")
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

	finalizeReload(oldSrv, newSrv, oldStore, time.Second, nil)

	assert.Equal(t, []string{
		"old.shutdown.start",
		"old.shutdown.end",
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
	// The test closed the listener to free the port, but on a busy host
	// another process can grab it first — retry briefly instead of failing.
	var ln net.Listener
	var err error
	for i := 0; i < 40; i++ {
		ln, err = net.Listen("tcp", "127.0.0.1:"+port)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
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

	oldSrv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil)
	require.NoError(t, err)
	defer oldSrv.Shutdown(5 * time.Second)
	oldSrv.StartPreload()
	waitPreload("initial startup")

	newSrv, err := server.New(cfg, logs, nil, st, server.BuildInfo{}, nil, nil)
	require.NoError(t, err)
	defer newSrv.Shutdown(5 * time.Second)

	finalizeReload(oldSrv, newSrv, nil, 5*time.Second, logs.ProxyLogs)
	waitPreload("post-reload")
}
