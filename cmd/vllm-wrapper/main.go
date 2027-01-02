package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// sleepLevel represents the vLLM sleep level.
type sleepLevel int

const (
	sleepLevel1 sleepLevel = 1
)

// vllmWrapper serves as a cmd/cmdStop wrapper for vLLM with sleep mode.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <command> [args]\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Commands:\n")
		fmt.Fprintf(os.Stderr, "  serve    Start as a forward proxy (for cmd)\n")
		fmt.Fprintf(os.Stderr, "  sleep    Put vLLM to sleep (for cmdStop)\n")
		os.Exit(1)
	}

	switch os.Args[1] {
	case "serve":
		if err := serveCmd(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
	case "sleep":
		sleepCmd(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", os.Args[1])
		os.Exit(1)
	}
}

// Reserve the proxy address before doing anything that could launch or
// wake a model. Bind without listening: even a TCP readiness probe must
// fail until the upstream is ready.
func reserveProxyAddress(address string) (*os.File, error) {
	addr, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		return nil, err
	}
	wildcard := len(addr.IP) == 0 || addr.IP.IsUnspecified()
	if wildcard || addr.IP.To4() == nil {
		sa := &unix.SockaddrInet6{Port: addr.Port}
		if !wildcard {
			copy(sa.Addr[:], addr.IP.To16())
		}
		if addr.Zone != "" {
			if index, err := strconv.ParseUint(addr.Zone, 10, 32); err == nil {
				sa.ZoneId = uint32(index)
			} else {
				iface, err := net.InterfaceByName(addr.Zone)
				if err != nil {
					return nil, err
				}
				sa.ZoneId = uint32(iface.Index)
			}
		}
		socket, err := bindProxySocket(unix.AF_INET6, sa, wildcard)
		if !wildcard || (err != unix.EAFNOSUPPORT && err != unix.EPROTONOSUPPORT && err != unix.ENOPROTOOPT && err != unix.EADDRNOTAVAIL) {
			return socket, err
		}
	}
	sa := &unix.SockaddrInet4{Port: addr.Port}
	if !wildcard {
		copy(sa.Addr[:], addr.IP.To4())
	}
	return bindProxySocket(unix.AF_INET, sa, false)
}

func bindProxySocket(family int, addr unix.Sockaddr, dualStack bool) (*os.File, error) {
	fd, err := unix.Socket(family, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	if dualStack {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0)
	}
	if err == nil {
		err = unix.Bind(fd, addr)
	}
	// Allow a restart with connections in TIME_WAIT. Do not leave reuse
	// enabled while bound but not listening: on Linux another process
	// could otherwise bind the same address during model startup.
	if err == unix.EADDRINUSE {
		if err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err == nil {
			err = unix.Bind(fd, addr)
		}
		if err == nil {
			err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 0)
		}
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "proxy"), nil
}

func listenProxy(socket *os.File) (net.Listener, error) {
	fd := int(socket.Fd())
	// Linux checks for sockets in TIME_WAIT again at listen time.
	// Re-enable reuse here, after the exclusive startup reservation.
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		return nil, err
	}
	if err := unix.Listen(fd, unix.SOMAXCONN); err != nil {
		return nil, err
	}
	return net.FileListener(socket)
}

// serveCmd implements the serve subcommand.
func serveCmd(args []string) error {
	var (
		vllmURL     string
		listenAddr  string
		sleepLevel  int
		healthPath  string
		waitTimeout time.Duration
		journalUnit string
	)
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.StringVar(&vllmURL, "vllm-url", "", "Base URL of vLLM server (e.g., http://127.0.0.1:8000)")
	fs.StringVar(&listenAddr, "listen", "", "Address to listen on (e.g., :$PORT)")
	fs.IntVar(&sleepLevel, "sleep-level", 1, "Sleep level to use when sleeping (default 1)")
	fs.StringVar(&healthPath, "health-path", "/health", "Health check path (default /health)")
	fs.DurationVar(&waitTimeout, "wait-timeout", 120*time.Second, "Maximum time for daemon discovery, wake-up and readiness")
	fs.StringVar(&journalUnit, "journal-unit", "", "User systemd unit whose logs should be forwarded to stdout")
	fs.Parse(args)
	startArgs := fs.Args()

	if vllmURL == "" {
		return fmt.Errorf("--vllm-url is required")
	}
	if listenAddr == "" {
		return fmt.Errorf("--listen is required")
	}
	if len(startArgs) == 0 {
		return fmt.Errorf("a daemon command after -- is required")
	}

	// Ensure vLLM URL does not have trailing slash.
	vllmURL = strings.TrimRight(vllmURL, "/")

	socket, err := reserveProxyAddress(listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	defer socket.Close()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	if journalUnit != "" {
		stop, err := startJournalForwarder(journalUnit)
		if err != nil {
			log.Printf("Warning: failed to forward logs from %s: %v", journalUnit, err)
		} else {
			defer stop()
		}
	}

	// A stop can arrive while the first health check is still pending.
	startup, cancelStartup := context.WithTimeout(context.Background(), waitTimeout)
	prepared := make(chan error, 1)
	go func() {
		prepared <- prepareDaemon(startup, startArgs, vllmURL, healthPath)
	}()
	select {
	case err := <-prepared:
		cancelStartup()
		if err != nil {
			return fmt.Errorf("failed to prepare vLLM daemon: %w", err)
		}
	case sig := <-signals:
		cancelStartup()
		<-prepared
		return fmt.Errorf("vLLM startup interrupted by %s", sig)
	}

	proxyURL, err := url.Parse(vllmURL)
	if err != nil {
		return fmt.Errorf("invalid vLLM URL %q: %w", vllmURL, err)
	}
	proxy := httputil.NewSingleHostReverseProxy(proxyURL)

	// Modify response to disable buffering for streaming. Upstream CORS headers
	// are deliberately left in place: this wrapper has no CORS middleware of its
	// own, and llama-swap strips them when it proxies through; see issue #85.
	proxy.ModifyResponse = func(resp *http.Response) error {
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			resp.Header.Set("X-Accel-Buffering", "no")
		}
		return nil
	}

	listener, err := listenProxy(socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	socket.Close() // FileListener owns a duplicate.
	srv := &http.Server{Handler: proxy}

	// Return serve errors so the journal forwarder is always stopped.
	log.Printf("Starting vllm-wrapper serve on %s -> %s", listener.Addr(), vllmURL)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	var sig os.Signal
	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case sig = <-signals:
		signal.Stop(signals)
	}

	log.Println("Shutting down vllm-wrapper serve...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdownProxy(ctx, srv, sig, vllmURL, sleepLevel); err != nil {
		return fmt.Errorf("server shutdown failed: %w", err)
	}
	log.Println("Server stopped")
	return nil
}

// Drain active requests before asking the model to sleep. Both steps
// share the shutdown budget, even if the daemon stops responding.
func shutdownProxy(ctx context.Context, srv *http.Server, sig os.Signal, vllmURL string, sleepLevel int) error {
	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	if sig == syscall.SIGTERM {
		log.Printf("SIGTERM received, putting vLLM to sleep (level %d)", sleepLevel)
		if err := sleepVLLM(ctx, vllmURL, sleepLevel); err != nil {
			log.Printf("Warning: failed to put vLLM to sleep: %v", err)
		} else {
			log.Printf("Successfully put vLLM to sleep (level %d)", sleepLevel)
		}
	}

	return nil
}

// sleepCmd implements the sleep subcommand.
func sleepCmd(args []string) {
	var (
		vllmURL    string
		sleepLevel int
		stopPID    int
	)
	fs := flag.NewFlagSet("sleep", flag.ExitOnError)
	fs.StringVar(&vllmURL, "vllm-url", "", "Base URL of vLLM server (e.g., http://127.0.0.1:8000)")
	fs.IntVar(&sleepLevel, "sleep-level", 1, "Sleep level to use (default 1)")
	fs.IntVar(&stopPID, "stop-pid", 0, "PID of the serve proxy to terminate after vLLM successfully enters sleep mode")
	fs.Parse(args)

	if vllmURL == "" {
		log.Fatalf("--vllm-url is required")
	}
	vllmURL = strings.TrimRight(vllmURL, "/")

	// Prepare sleep request body.
	body := map[string]int{"level": sleepLevel}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		log.Fatalf("Failed to marshal sleep request: %v", err)
	}

	// Send POST to /sleep endpoint.
	resp, err := http.Post(vllmURL+"/sleep", "application/json", strings.NewReader(string(jsonBody)))
	if err != nil {
		log.Fatalf("Failed to send sleep request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Fatalf("vLLM sleep request failed with status %d: %v", resp.StatusCode, resp.Status)
	}

	log.Printf("Successfully put vLLM to sleep (level %d)", sleepLevel)

	if stopPID > 0 {
		if err := syscall.Kill(stopPID, syscall.SIGTERM); err != nil {
			log.Fatalf("Failed to stop serve proxy process %d: %v", stopPID, err)
		}
		log.Printf("Sent SIGTERM to serve proxy process %d", stopPID)
	}
}

// sleepVLLM sends a POST to /sleep to put the vLLM daemon to sleep.
func sleepVLLM(ctx context.Context, vllmURL string, sleepLevel int) error {
	body := map[string]int{"level": sleepLevel}
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("failed to marshal sleep request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, vllmURL+"/sleep", strings.NewReader(string(jsonBody)))
	if err != nil {
		return fmt.Errorf("failed to create sleep request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send sleep request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("vLLM sleep request failed with status %d: %s", resp.StatusCode, resp.Status)
	}

	return nil
}

// prepareDaemon shares one startup deadline across the initial health check,
// wake-up and any polling needed after launching the daemon.
func prepareDaemon(ctx context.Context, startArgs []string, vllmURL, healthPath string) error {
	health, err := http.NewRequestWithContext(ctx, http.MethodGet, vllmURL+healthPath, nil)
	if err != nil {
		return err
	}
	healthErr := checkHealthy(health)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if healthErr != nil {
		log.Printf("vLLM health check failed: %v, attempting to wake up", healthErr)
	} else {
		log.Printf("vLLM daemon is reachable at %s, attempting to wake up if asleep", health.URL)
	}
	// A healthy daemon may still be asleep. Only a failed health check
	// and a failed wake-up justify starting another process.
	if err := wakeUpVLLM(ctx, vllmURL); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if healthErr != nil {
			log.Printf("Wake up failed: %v, attempting to start daemon", err)
			return startDaemon(startArgs, health)
		}
		log.Printf("Warning: wake up failed (but continuing): %v", err)
	}
	if healthErr == nil {
		// Keep the shorter recheck for a daemon that was already up.
		recheck, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		health = health.WithContext(recheck)
	}
	log.Printf("Waiting for vLLM to be healthy after wake up")
	return waitForHealthy(health)
}

// wakeUpVLLM sends a POST to /wake_up to wake the vLLM daemon.
func wakeUpVLLM(ctx context.Context, vllmURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, vllmURL+"/wake_up", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to POST /wake_up: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		// Some versions might return 204 No Content.
		return fmt.Errorf("/wake_up returned unexpected status %d: %s", resp.StatusCode, resp.Status)
	}
	return nil
}

// waitForHealthy retries the same bodyless GET until startup expires.
func waitForHealthy(req *http.Request) error {
	ctx := req.Context()
	for {
		if checkHealthy(req) == nil {
			return context.Cause(ctx)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

func checkHealthy(req *http.Request) error {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return nil
}

// startJournalForwarder forwards new log entries from a user systemd unit to stdout.
func startJournalForwarder(unit string) (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(
		ctx,
		"journalctl",
		"--user-unit="+unit,
		"--follow",
		"--lines=0",
		"--output=cat",
		"--no-pager",
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to start journalctl for %s: %w", unit, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		err := cmd.Wait()
		if ctx.Err() == nil && err != nil {
			log.Printf("Journal forwarding for %s stopped: %v", unit, err)
		}
	}()

	return func() {
		cancel()
		<-done
	}, nil
}

// startDaemon executes the start command and waits for the vLLM daemon to become healthy.
func startDaemon(startArgs []string, health *http.Request) error {
	if err := health.Context().Err(); err != nil {
		return err
	}
	// The daemon must outlive the startup context after a successful launch.
	cmd := exec.Command(startArgs[0], startArgs[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start daemon command: %w", err)
	}
	// A service manager may exit successfully while vLLM is still starting.
	// Reap the command in either case, but only a failure ends the health wait.
	ctx, cancel := context.WithCancelCause(health.Context())
	defer cancel(nil)
	done := make(chan struct{})
	log.Printf("Started daemon with PID %d, waiting for healthy state", cmd.Process.Pid)
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil {
			cancel(fmt.Errorf("start command failed: %w", err))
		}
	}()
	if err := waitForHealthy(health.WithContext(ctx)); err != nil {
		_ = cmd.Process.Kill()
		<-done
		return fmt.Errorf("daemon did not become healthy: %w", err)
	}
	return nil
}
