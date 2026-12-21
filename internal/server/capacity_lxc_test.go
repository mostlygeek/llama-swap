package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/require"
)

var (
	lxcBuildOnce sync.Once
	lxcBuildDir  string
	lxcBuildErr  error
	lxcBinary    string
	lxcResponder string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if lxcBuildDir != "" {
		_ = os.RemoveAll(lxcBuildDir)
	}
	os.Exit(code)
}

func buildLXCFixtures(t *testing.T) (string, string) {
	t.Helper()
	lxcBuildOnce.Do(func() {
		lxcBuildDir, lxcBuildErr = os.MkdirTemp("", "llama-swap-lxc-test-")
		if lxcBuildErr != nil {
			return
		}
		root, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			lxcBuildErr = err
			return
		}
		lxcBinary = filepath.Join(lxcBuildDir, "llama-swap")
		lxcResponder = filepath.Join(lxcBuildDir, "simple-responder")
		for _, build := range [][]string{
			{"build", "-o", lxcBinary, "."},
			{"build", "-o", lxcResponder, "./cmd/simple-responder"},
		} {
			cmd := exec.Command("go", build...)
			cmd.Dir = root
			if output, err := cmd.CombinedOutput(); err != nil {
				lxcBuildErr = fmt.Errorf("go %s: %w\n%s", strings.Join(build, " "), err, output)
				return
			}
		}
	})
	if lxcBuildErr != nil {
		t.Fatal(lxcBuildErr)
	}
	return lxcBinary, lxcResponder
}

func TestServer_LXCPlacementKeepsReadyModelsServing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the LXC PID namespace regression is Linux-only")
	}
	binary, responder := buildLXCFixtures(t)
	dir := t.TempDir()
	statePath := filepath.Join(dir, "driver-state")
	logPath := filepath.Join(dir, "driver-queries")
	childPIDPath := filepath.Join(dir, "backend-pid")
	require.NoError(t, os.WriteFile(statePath, []byte("boot"), 0o600))

	nvidiaScript := `#!/bin/sh
state=$(cat "$FAKE_NVIDIA_STATE")
echo "$state $*" >> "$FAKE_NVIDIA_LOG"
case "$*" in
  *--query-compute-apps=*)
    case "$state" in hang) exec sleep 30 ;; esac
    case "$*" in
      *GPU-11111111-1111-1111-1111-111111111111*) printf 'GPU-11111111-1111-1111-1111-111111111111, 2370453, 24464\n' ;;
      *GPU-22222222-2222-2222-2222-222222222222*) printf 'No running processes found.\n' ;;
      *) printf 'GPU-11111111-1111-1111-1111-111111111111, 2370453, 24464\n' ;;
    esac
    ;;
  *--query-gpu=uuid,memory.total,memory.used,memory.reserved*)
    case "$state" in
      hang) exec sleep 30 ;;
      gpu1-gone)
        case "$*" in
          *GPU-22222222-2222-2222-2222-222222222222*) echo 'GPU unavailable' >&2; exit 1 ;;
        esac
        ;;
    esac
    case "$state:$*" in
      boot:*'-i '*)
        while [ "$state" = boot ]; do
          sleep 0.02
          state=$(cat "$FAKE_NVIDIA_STATE")
        done
        ;;
    esac
    case "$*" in
      *GPU-11111111-1111-1111-1111-111111111111*) printf 'GPU-11111111-1111-1111-1111-111111111111, 24576, 24464, 512\n' ;;
      *GPU-22222222-2222-2222-2222-222222222222*) printf 'GPU-22222222-2222-2222-2222-222222222222, 24576, 0, 0\n' ;;
      *) printf 'GPU-11111111-1111-1111-1111-111111111111, 24576, 24464, 512\nGPU-22222222-2222-2222-2222-222222222222, 24576, 0, 0\n' ;;
    esac
    ;;
  *--query-gpu=uuid*)
    case "$state:$*" in
      gpu1-gone:*GPU-22222222-2222-2222-2222-222222222222*) echo 'GPU unavailable' >&2; exit 1 ;;
    esac
    case "$*" in
      *GPU-11111111-1111-1111-1111-111111111111*) printf 'GPU-11111111-1111-1111-1111-111111111111\n' ;;
      *GPU-22222222-2222-2222-2222-222222222222*) printf 'GPU-22222222-2222-2222-2222-222222222222\n' ;;
      *) printf 'GPU-11111111-1111-1111-1111-111111111111\nGPU-22222222-2222-2222-2222-222222222222\n' ;;
    esac
    ;;
  *) exit 2 ;;
esac
`
	nvidiaDir := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(nvidiaDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(nvidiaDir, "nvidia-smi"), []byte(nvidiaScript), 0o755))
	backend := filepath.Join(nvidiaDir, "llama-server")
	backendScript := `#!/bin/sh
port=8080
echo $$ > "$FAKE_CHILD_PID_FILE"
while [ "$#" -gt 0 ]; do
  if [ "$1" = --port ] && [ "$#" -gt 1 ]; then port=$2; shift 2; else shift; fi
done
exec "$SIMPLE_RESPONDER" -port "$port" -silent
`
	require.NoError(t, os.WriteFile(backend, []byte(backendScript), 0o755))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	startPortListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	startPort := startPortListener.Addr().(*net.TCPAddr).Port
	require.NoError(t, startPortListener.Close())
	configPath := filepath.Join(dir, "config.yaml")
	rawConfig := fmt.Sprintf(`startPort: %d
models:
  lxc-model:
    cmd: >-
      %s --model /models/23.3GiB.gguf -np 1 -np 2 --port %d
    proxy: http://127.0.0.1:%d
    checkEndpoint: /health
    placement:
      singleMiB: 23859
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - {uuid: GPU-11111111-1111-1111-1111-111111111111}
            - {uuid: GPU-22222222-2222-2222-2222-222222222222}
`, startPort, backend, startPort, startPort)
	require.NoError(t, os.WriteFile(configPath, []byte(rawConfig), 0o600))
	t.Setenv("PATH", nvidiaDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NVIDIA_STATE", statePath)
	t.Setenv("FAKE_NVIDIA_LOG", logPath)
	t.Setenv("SIMPLE_RESPONDER", responder)
	if _, err := config.LoadConfigSources(configPath, ""); err != nil {
		t.Fatalf("generated config did not validate: %v\n%s", err, rawConfig)
	}
	cmd := exec.Command(binary, "-config", configPath, "-listen", address)
	cmd.Env = append(os.Environ(),
		"PATH="+nvidiaDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_NVIDIA_STATE="+statePath,
		"FAKE_NVIDIA_LOG="+logPath,
		"FAKE_CHILD_PID_FILE="+childPIDPath,
		"SIMPLE_RESPONDER="+responder,
	)
	logFile, err := os.Create(filepath.Join(dir, "llama-swap.log"))
	require.NoError(t, err)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
			}
		}
		_ = logFile.Close()
	})

	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + address
	healthy := false
	healthDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(healthDeadline) {
		response, err := client.Get(baseURL + "/health")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !healthy {
		logs, _ := os.ReadFile(filepath.Join(dir, "llama-swap.log"))
		t.Fatalf("llama-swap did not start:\n%s\nconfig:\n%s", logs, rawConfig)
	}
	postChat := func(timeout time.Duration) error {
		requestClient := &http.Client{Timeout: timeout}
		request, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", strings.NewReader(`{"model":"lxc-model","messages":[{"role":"user","content":"test"}]}`))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := requestClient.Do(request)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			return fmt.Errorf("chat status %d: %s", response.StatusCode, body)
		}
		_, err = io.Copy(io.Discard, response.Body)
		return err
	}
	if err := postChat(15 * time.Second); err != nil {
		logs, _ := os.ReadFile(filepath.Join(dir, "llama-swap.log"))
		driverLog, _ := os.ReadFile(logPath)
		t.Fatalf("first load: %v\nllama-swap logs:\n%s\ndriver queries:\n%s", err, logs, driverLog)
	}
	require.NotEqual(t, 2370453, cmd.Process.Pid, "fake host-namespace PID must differ from the server child PID")
	var childPID int
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(childPIDPath)
		if err != nil {
			return false
		}
		childPID, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && childPID > 0
	}, time.Second, 10*time.Millisecond)
	require.NotEqual(t, 2370453, childPID, "fake host-namespace PID must differ from the model child PID")
	logs, err := os.ReadFile(filepath.Join(dir, "llama-swap.log"))
	require.NoError(t, err)
	require.NotContains(t, string(logs), "GPU UUID is absent from the current driver inventory")
	require.NoError(t, os.WriteFile(statePath+".tmp", []byte("healthy"), 0o600))
	require.NoError(t, os.Rename(statePath+".tmp", statePath))

	readPlacement := func(timeout time.Duration) (map[string]any, error) {
		requestClient := &http.Client{Timeout: timeout}
		response, err := requestClient.Get(baseURL + "/api/placement")
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(response.Body)
			return nil, fmt.Errorf("placement status %d: %s", response.StatusCode, body)
		}
		var status map[string]any
		err = json.NewDecoder(response.Body).Decode(&status)
		return status, err
	}
	var status map[string]any
	statusReady := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		status, err = readPlacement(time.Second)
		if err == nil && strings.Contains(fmt.Sprint(status), "memoryFresh:true") {
			statusReady = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !statusReady {
		logs, _ := os.ReadFile(filepath.Join(dir, "llama-swap.log"))
		driverLog, _ := os.ReadFile(logPath)
		t.Fatalf("driver sample did not become fresh: status=%v\nllama-swap logs:\n%s\ndriver queries:\n%s", status, logs, driverLog)
	}
	encodedStatus, err := json.Marshal(status)
	require.NoError(t, err)
	require.Contains(t, string(encodedStatus), `"externalBytes":634388480`)
	require.Contains(t, string(encodedStatus), `"effectiveBytes":0`)
	require.Contains(t, string(encodedStatus), `"slots":2`)
	logs, err = os.ReadFile(filepath.Join(dir, "llama-swap.log"))
	require.NoError(t, err)
	require.NotContains(t, string(logs), "GPU UUID is absent from the current driver inventory")

	var wg sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errors <- postChat(20 * time.Second)
		}()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}

	require.NoError(t, os.WriteFile(statePath+".tmp", []byte("gpu1-gone"), 0o600))
	require.NoError(t, os.Rename(statePath+".tmp", statePath))
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(logPath)
		return err == nil && strings.Contains(string(data), "gpu1-gone -i GPU-22222222-2222-2222-2222-222222222222")
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, http.StatusOK, func() int {
		response, err := client.Get(baseURL + "/api/placement")
		if err != nil {
			return 0
		}
		defer response.Body.Close()
		return response.StatusCode
	}())
	require.NoError(t, postChat(5*time.Second), "GPU0 resident stopped serving after GPU1 disappeared")

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	offset := len(data)
	require.NoError(t, os.WriteFile(statePath+".tmp", []byte("hang"), 0o600))
	require.NoError(t, os.Rename(statePath+".tmp", statePath))
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(logPath)
		return err == nil && len(data) > offset && strings.Contains(string(data[offset:]), "hang -i GPU-11111111-1111-1111-1111-111111111111")
	}, 5*time.Second, 20*time.Millisecond)
	_, err = readPlacement(time.Second)
	require.NoError(t, err, "placement telemetry waited on a blocked driver query")
	require.NoError(t, postChat(5*time.Second), "ready resident stopped serving while telemetry was blocked")
}
