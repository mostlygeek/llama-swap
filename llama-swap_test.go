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

func TestRunPrintConfig_MissingAuthFile(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
auth:
  - use: authFile
    settings:
      path: `+filepath.Join(dir, "missing.yaml")+`
models:
  model1:
    cmd: server --port ${PORT}
`), 0644))

	var buf strings.Builder
	code := runPrintConfig(configPath, "", ".", &buf)

	assert.Equal(t, 1, code)
	assert.Contains(t, buf.String(), "building auth hooks")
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
