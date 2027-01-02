package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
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

func TestLogOutput_ClosedPipe(t *testing.T) {
	const child = "LLAMA_SWAP_TEST_CLOSED_PIPE"
	if os.Getenv(child) == "1" {
		stop := watchBrokenPipes()
		defer stop()
		defer os.Stdout.Close()
		if _, err := os.Stdout.Write([]byte("collector disconnected\n")); err == nil {
			t.Fatal("expected a write error")
		}
		return
	}

	// A write to file descriptor 1 can terminate the process before Write
	// returns an error. Exercise it in a child with no reader.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer w.Close()
	require.NoError(t, r.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLogOutput_ClosedPipe$")
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.Stdout = w
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Run())
}

func TestLogOutput_ErrorExit(t *testing.T) {
	const child = "LLAMA_SWAP_TEST_ERROR_EXIT"
	const lastLine = "before startup failure"
	if os.Getenv(child) == "1" {
		logs := logmon.NewGroup(os.Stdout, true, false, false)
		logs.ProxyLogs.Info(strings.Repeat("x", 256<<10))
		logs.ProxyLogs.Info(lastLine)
		exitWithError(logs)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLogOutput_ErrorExit$")
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.Output()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitCode())
	require.True(t, strings.Contains(string(out), lastLine), "lost the final proxy log on error exit")
}
