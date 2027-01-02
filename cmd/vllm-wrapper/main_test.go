package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWakeUpVLLM(t *testing.T) {
	// Test successful wake up
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/wake_up" {
			t.Errorf("Unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	if err := wakeUpVLLM(t.Context(), ts.URL); err != nil {
		t.Fatalf("wakeUpVLLM failed: %v", err)
	}

	// Test failure when server returns error
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/wake_up" {
			t.Errorf("Unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts2.Close()

	if err := wakeUpVLLM(t.Context(), ts2.URL); err == nil {
		t.Errorf("wakeUpVLLM expected error for non-200 response")
	}
}

func TestWaitForHealthy(t *testing.T) {
	// Test successful health check
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("Unexpected path: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer ts.Close()

	if err := waitForHealthy(healthProbe(t, ts.URL+"/v1/models", 2*time.Second)); err != nil {
		t.Fatalf("waitForHealthy failed: %v", err)
	}

	// Test timeout: server delays response longer than context timeout
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Delay 2 seconds
		time.Sleep(2 * time.Second)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"data":[]}`))
	}))
	defer ts2.Close()

	err := waitForHealthy(healthProbe(t, ts2.URL+"/v1/models", 1*time.Second))
	if err == nil {
		t.Errorf("waitForHealthy expected timeout error")
		return
	}
	if err != context.DeadlineExceeded {
		t.Errorf("waitForHealthy expected context deadline exceeded, got %v", err)
	}
}

func TestSleepCommandMarshal(t *testing.T) {
	// We test the sleep command by checking the JSON marshaling we use in sleepCmd.
	// Since sleepCmd is not easily unit-testable without exposing more, we test the structure.
	body := map[string]int{"level": 1}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("Failed to marshal: %v", err)
	}
	expected := `{"level":1}`
	if string(data) != expected {
		t.Errorf("Expected %s, got %s", expected, string(data))
	}
}

func TestStartDaemon_ExitDuringHealthCheck(t *testing.T) {
	// Make the child fail only after the wrapper is inside the health request.
	marker := filepath.Join(t.TempDir(), "checking")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(marker, nil, 0600); err != nil {
			t.Error(err)
		}
		<-r.Context().Done()
	}))
	defer ts.Close()
	args := []string{"/bin/sh", "-c", `while [ ! -f "$1" ]; do sleep .01; done; exit 23`, "sh", marker}
	err := startDaemon(args, healthProbe(t, ts.URL, 2*time.Second))
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("expected launcher exit status 23, got %v", err)
	}
}

func TestStartDaemon_SuccessfulLauncher(t *testing.T) {
	// A service manager can return successfully before its daemon is ready.
	var attempts atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	if err := startDaemon([]string{"true"}, healthProbe(t, ts.URL, 3*time.Second)); err != nil {
		t.Fatalf("waiting for the service after launcher success: %v", err)
	}
}

// TestStartDaemon tests that startDaemon returns an error when the start command exits
// quickly and the daemon does not become healthy.
func TestStartDaemon(t *testing.T) {
	// Use a start command that exits immediately (true) and a health URL that will not respond.
	err := startDaemon([]string{"true"}, healthProbe(t, "http://127.0.0.1:12345/health", 10*time.Millisecond))
	if err == nil {
		t.Fatalf("startDaemon expected error but got nil")
	}
	if !strings.Contains(err.Error(), "daemon did not become healthy") {
		t.Errorf("error expected to contain 'daemon did not become healthy', got %v", err)
	}
}

// TestStartDaemonArgv verifies that multiple startArgs are passed as separate argv values.
func TestStartDaemonArgv(t *testing.T) {
	tmpDir := t.TempDir()
	argvFile := filepath.Join(tmpDir, "argv.txt")

	script := filepath.Join(tmpDir, "write-argv.sh")
	if err := os.WriteFile(script, []byte(
		"#!/bin/bash\nprintf '%s\n' \"$@\" > \""+argvFile+"\"\nexit 0\n",
	), 0755); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	// Invoke the same interpreter directly so the deadline measures argv
	// handling without the first launch of a temporary executable.
	err := startDaemon([]string{"/bin/bash", script, "arg1", "arg2", "arg3"}, healthProbe(t, "http://127.0.0.1:12345/health", 100*time.Millisecond))
	if err == nil {
		t.Fatal("expected error (health check fails)")
	}

	content, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	got := strings.Split(strings.TrimSpace(string(content)), "\n")
	want := []string{"arg1", "arg2", "arg3"}
	if len(got) != len(want) {
		t.Fatalf("argv length: got %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d]: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestWaitForHealthy_DeadlineDuringRetry(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	start := time.Now()
	if err := waitForHealthy(healthProbe(t, ts.URL+"/health", 50*time.Millisecond)); err != context.DeadlineExceeded {
		t.Fatalf("expected a startup deadline, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 750*time.Millisecond {
		t.Fatalf("the retry sleep outlasted the startup deadline: %v", elapsed)
	}
}

func healthProbe(t *testing.T, url string, timeout time.Duration) *http.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestPrepareDaemon_CancelsPendingRequest(t *testing.T) {
	for _, phase := range []string{"health", "wake", "wake after 503"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopped := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ready" && phase != "health" {
					if phase == "wake after 503" {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				cancel()
				select {
				case <-r.Context().Done():
					close(stopped)
				case <-time.After(2 * time.Second):
					t.Error("startup request was not cancelled")
				}
			}))
			defer server.Close()
			if err := prepareDaemon(ctx, []string{"must-not-start"}, server.URL, "/ready"); err != context.Canceled {
				t.Fatalf("startup returned %v, want cancellation", err)
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("daemon still handling a cancelled request")
			}
		})
	}
}

func TestJournal_StopsOnPrepareError(t *testing.T) {
	if url := os.Getenv("VLLM_TEST_UPSTREAM"); url != "" {
		os.Args = []string{"vllm-wrapper", "serve", "--vllm-url", url, "--listen", "127.0.0.1:0", "--journal-unit", "fixture", "--wait-timeout", "10s", "--", "/usr/bin/false"}
		main()
		return
	}

	// An orphaned journalctl keeps the wrapper's inherited output open.
	dir := t.TempDir()
	journal := filepath.Join(dir, "journalctl")
	const script = "#!/bin/sh\necho following\nexec /bin/sleep 15\n"
	if err := os.WriteFile(journal, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-ready:
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-r.Context().Done():
		}
	}))
	defer ts.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJournal_StopsOnPrepareError$")
	cmd.Env = append(os.Environ(), "PATH="+dir, "VLLM_TEST_UPSTREAM="+ts.URL)
	cmd.Stdout = w
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := r.SetReadDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("following\n"))
	_, err = io.ReadFull(r, buf)
	close(ready)
	if err != nil || string(buf) != "following\n" {
		t.Errorf("journal did not start: %q, %v", buf, err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(stderr.String(), "start command failed") {
		t.Fatalf("expected launcher failure, got %v: %s", err, stderr.String())
	}
	if err := r.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatalf("journal still holds output after serve exited: %v", err)
	}
}

func TestShutdownProxy_DrainsBeforeSleep(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		w.(http.Flusher).Flush()
		select {
		case <-release:
			io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer proxy.Close()
	proxy.Config.RegisterOnShutdown(func() { close(release) })
	response, err := http.Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	slept := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-finished:
		default:
			t.Error("sleep started before the streaming handler finished")
		}
		close(slept)
	}))
	defer model.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := shutdownProxy(ctx, proxy.Config, syscall.SIGTERM, model.URL, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-slept:
	default:
		t.Fatal("expected sleep after SIGTERM")
	}
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "data: [DONE]\n\n" {
		t.Fatalf("stream ended with %q, %v", body, err)
	}
}

func TestShutdownProxy_CancelsSleep(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		cancel()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(time.Second):
		}
	}))
	defer model.Close()
	shutdownProxy(ctx, &http.Server{}, syscall.SIGTERM, model.URL, 1)
	select {
	case <-canceled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("sleep outlived shutdown context")
	}
}

func TestServe_BindsBeforePreparingModel(t *testing.T) {
	if addr := os.Getenv("VLLM_TEST_BUSY_ADDR"); addr != "" {
		os.Args = []string{"vllm-wrapper", "serve", "--listen", addr, "--vllm-url", os.Getenv("VLLM_TEST_MODEL_URL"), "--", "true"}
		main()
		return
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer model.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServe_BindsBeforePreparingModel$")
	cmd.Env = append(os.Environ(), "VLLM_TEST_BUSY_ADDR="+busy.Addr().String(), "VLLM_TEST_MODEL_URL="+model.URL)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(strings.ToLower(string(out)), "listen on "+busy.Addr().String()) {
		t.Fatalf("expected a listen error for %s, got %v: %s", busy.Addr(), err, out)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("contacted model %d times despite busy proxy port", n)
	}
}

func TestReservedProxy_DoesNotAcceptConnections(t *testing.T) {
	socket, err := reserveProxyAddress("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	addr, err := unix.Getsockname(int(socket.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	target := fmt.Sprintf("127.0.0.1:%d", addr.(*unix.SockaddrInet4).Port)
	if other, err := reserveProxyAddress(target); err == nil {
		other.Close()
		t.Fatal("second wrapper reserved the same address")
	}
	if conn, err := net.DialTimeout("tcp", target, 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("TCP readiness probe succeeded before startup completed")
	}
	listener, err := listenProxy(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.DialTimeout("tcp", target, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestReservedProxy_ListenAndRestart(t *testing.T) {
	for _, tc := range []struct{ name, bind, dial string }{
		{"wildcard", "", "127.0.0.1"},
		{"IPv4", "127.0.0.1", "127.0.0.1"},
		{"IPv6", "::1", "::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.dial == "::1" {
				probe, err := net.Listen("tcp6", "[::1]:0")
				if err != nil {
					t.Skipf("IPv6 loopback unavailable: %v", err)
				}
				probe.Close()
			}
			listen := func(port string) net.Listener {
				t.Helper()
				socket, err := reserveProxyAddress(net.JoinHostPort(tc.bind, port))
				if err != nil {
					t.Fatal(err)
				}
				defer socket.Close()
				listener, err := listenProxy(socket)
				if err != nil {
					t.Fatal(err)
				}
				return listener
			}

			listener := listen("0")
			defer listener.Close()
			port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
			client, err := net.DialTimeout("tcp", net.JoinHostPort(tc.dial, port), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			server, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			// Have the server close first so its port can be in TIME_WAIT
			// when the wrapper starts again.
			server.Close()
			if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, client); err != nil {
				t.Fatal(err)
			}
			client.Close()
			listener.Close()
			listen(port).Close()
		})
	}
}
