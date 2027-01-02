package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/store"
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

func TestGuardReload_ShutdownWaitsForCleanup(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	reload, stop := guardReload(func() {
		close(entered)
		<-release
	})
	go reload()
	<-entered
	reload() // shutdown must discard this pending pass
	done := make(chan struct{})
	go func() { stop(); close(done) }()
	select {
	case <-done:
		close(release)
		t.Fatal("shutdown returned before the previous server stopped")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not resume")
	}
	reload() // a late file change must not replace the final server
}

func TestGuardReload_CoalescesChangesDuringCleanup(t *testing.T) {
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	calls := 0
	reload, stop := guardReload(func() {
		calls++
		if calls == 1 {
			close(entered)
			<-release
		}
	})
	go func() { reload(); close(finished) }()
	<-entered
	for range 10 {
		reload()
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("reload did not finish")
	}
	stop()
	assert.Equal(t, 2, calls)
}

func TestStoreHandle_WaitsForLastRequest(t *testing.T) {
	var stores storePool
	h, err := stores.open(storePaths{})
	require.NoError(t, err)
	ctx := t.Context()
	// Two requests can belong to different server instances sharing the
	// same store. Switching paths drops only the owner's reference.
	h.retain()
	h.retain()
	require.NoError(t, h.Close())
	require.NoError(t, h.Close()) // Shutdown may retire the same handle.
	require.NoError(t, h.db.KeyValue().Set(ctx, "test", "old"))
	require.NoError(t, h.release())
	_, _, err = h.db.Captures().Get(ctx, "missing")
	require.NoError(t, err)
	require.NoError(t, h.release())
	require.Error(t, h.db.KeyValue().Set(ctx, "test", "closed"))
	_, _, err = h.db.Captures().Get(ctx, "missing")
	require.Error(t, err)
}

func TestStorePaths_EquivalentFiles(t *testing.T) {
	var stores storePool
	dir := t.TempDir()
	t.Chdir(dir)
	a := storePaths{activity: filepath.Join(dir, "rows.db"), captures: filepath.Join(dir, "body.db")}
	h, err := stores.open(a)
	require.NoError(t, err)
	defer h.Close()
	assert.True(t, a.sameFiles(storePaths{activity: "rows.db", captures: "./body.db"}))
	assert.False(t, a.sameFiles(storePaths{activity: "rows.db"}))
	assert.False(t, a.sameFiles(storePaths{activity: "new.db", captures: "body.db"}))
	assert.True(t, storePaths{}.sameFiles(storePaths{}))
}

func TestStoreHandle_ReturnToRetiredFiles(t *testing.T) {
	var stores storePool
	dir := t.TempDir()
	a := storePaths{activity: filepath.Join(dir, "a.db"), captures: filepath.Join(dir, "a_captures.db")}
	first, err := stores.open(a)
	require.NoError(t, err)
	first.retain()
	defer first.release()
	b, err := stores.open(storePaths{activity: filepath.Join(dir, "b.db")})
	require.NoError(t, err)
	require.NoError(t, first.Close())

	t.Chdir(dir)
	active, err := stores.open(storePaths{activity: "a.db", captures: "a_captures.db"})
	require.NoError(t, err)
	defer active.Close()
	require.NoError(t, b.Close())

	// The last response admitted before the switch still writes through first.
	c := store.CaptureEntry{ID: "late", Data: []byte("old response")}
	require.NoError(t, first.db.Captures().Put(t.Context(), c))
	require.Equal(t, int64(len(c.Data)), active.db.Captures().Size().Compressed)
	require.NoError(t, active.db.Captures().Prune(t.Context(), 1))
	_, found, err := first.db.Captures().Get(t.Context(), c.ID)
	require.NoError(t, err)
	require.False(t, found)
}

func TestStoreHandle_ReleasedFilesAreReopened(t *testing.T) {
	var stores storePool
	paths := storePaths{activity: filepath.Join(t.TempDir(), "rows.db")}
	first, err := stores.open(paths)
	require.NoError(t, err)
	first.retain()
	require.NoError(t, first.Close())
	require.NoError(t, first.release())
	second, err := stores.open(paths)
	require.NoError(t, err)
	defer second.Close()
	require.NotSame(t, first, second)
	require.NoError(t, second.db.KeyValue().Set(t.Context(), "fresh", "ok"))
}
