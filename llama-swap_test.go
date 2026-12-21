package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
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

func TestServeHTTP_UnixSocketLifecycle(t *testing.T) {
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
	listener, _, err := listenHTTP("unix://"+path, "", "")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- serveHTTP(srv, listener, nil) }()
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

	_, _, err = listenHTTP("unix://"+path, "", "")
	require.Error(t, err)
	require.NoError(t, srv.Shutdown(t.Context()))
	require.ErrorIs(t, <-done, http.ErrServerClosed)
	assert.NoFileExists(t, path)

	require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
	_, _, err = listenHTTP("unix://"+path, "", "")
	require.Error(t, err)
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
			var fileErr *os.PathError
			_, _, err := listenHTTP("unix://"+path, tc.cert, tc.key)
			require.ErrorAs(t, err, &fileErr)
			assert.NoFileExists(t, path)
		})
	}
}

func TestListenHTTP_RequiresAbsoluteUnixPath(t *testing.T) {
	_, _, err := listenHTTP("unix://relative.sock", "", "")
	require.ErrorContains(t, err, "absolute")
}

// TestServeHTTP_TLSUsesCertificateLoadedAtListen removes the certificate and
// key files after listenHTTP returns: serving must not need to read them again.
func TestServeHTTP_TLSUsesCertificateLoadedAtListen(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600))

	listener, cert, err := listenHTTP("127.0.0.1:0", certFile, keyFile)
	require.NoError(t, err)
	require.NoError(t, os.Remove(certFile))
	require.NoError(t, os.Remove(keyFile))

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	done := make(chan error, 1)
	go func() { done <- serveHTTP(srv, listener, cert) }()
	t.Cleanup(func() { srv.Close() })

	roots := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(certDER)
	require.NoError(t, err)
	roots.AddCert(parsed)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}},
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get("https://" + listener.Addr().String() + "/")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, certDER, resp.TLS.PeerCertificates[0].Raw)

	require.NoError(t, srv.Shutdown(t.Context()))
	require.ErrorIs(t, <-done, http.ErrServerClosed)
}

// TestLlamaSwap_ListenFailureSkipsPreload runs main with a listener that
// cannot start. llama-swap must exit without starting the preloaded model,
// whose process would otherwise outlive it.
func TestLlamaSwap_ListenFailureSkipsPreload(t *testing.T) {
	if os.Getenv("LLAMA_SWAP_TEST_RUN_MAIN") == "1" {
		os.Args = append([]string{os.Args[0]}, strings.Split(os.Getenv("LLAMA_SWAP_TEST_ARGS"), "\n")...)
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the preloaded model's cmd uses touch")
	}

	held, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer held.Close()
	missingCert := filepath.Join(t.TempDir(), "missing.crt")

	for _, tc := range []struct {
		name, wantErr string
		args          []string
	}{
		{"address in use", held.Addr().String(), []string{"-listen", held.Addr().String()}},
		{"missing TLS files", missingCert, []string{"-listen", "127.0.0.1:0", "-tls-cert-file", missingCert, "-tls-key-file", missingCert}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "started")
			configPath := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf(`
hooks:
  on_startup:
    preload: [model1]
models:
  model1:
    cmd: touch %q
    proxy: http://127.0.0.1:9
`, marker)), 0644))

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLlamaSwap_ListenFailureSkipsPreload$")
			args := append([]string{"-config", configPath}, tc.args...)
			cmd.Env = append(os.Environ(),
				"LLAMA_SWAP_TEST_RUN_MAIN=1",
				"LLAMA_SWAP_TEST_ARGS="+strings.Join(args, "\n"),
			)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "output:\n%s", out)
			require.Equal(t, 1, exitErr.ExitCode(), "output:\n%s", out)
			require.Contains(t, string(out), "http server error")
			require.Contains(t, string(out), tc.wantErr)
			assert.NotContains(t, string(out), "listening")
			assert.NotContains(t, string(out), "preloading model")
			assert.Never(t, func() bool {
				_, err := os.Stat(marker)
				return err == nil
			}, 500*time.Millisecond, 10*time.Millisecond, "the preloaded model's cmd ran")
		})
	}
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
