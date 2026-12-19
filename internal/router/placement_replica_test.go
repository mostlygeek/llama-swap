package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

// gatedUpstream is a local fake inference server. Chat requests are held until
// unblock so tests can observe which process received them while they are in
// flight. Health answers are switchable for load-failure tests.
type gatedUpstream struct {
	server  *httptest.Server
	release chan struct{}
	once    sync.Once
	started chan string
	served  atomic.Int32
	healthy atomic.Bool
}

func newGatedUpstream(t *testing.T) *gatedUpstream {
	t.Helper()
	g := &gatedUpstream{
		release: make(chan struct{}),
		started: make(chan string, 16),
	}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			if g.healthy.Load() {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case r.URL.Path != "/v1/chat/completions":
			http.NotFound(w, r)
		default:
			body, _ := io.ReadAll(r.Body)
			g.served.Add(1)
			g.started <- string(body)
			<-g.release
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(func() {
		g.unblock()
		g.server.Close()
	})
	return g
}

func (g *gatedUpstream) unblock() {
	g.once.Do(func() { close(g.release) })
}

func loopbackPort(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	return port
}

func waitString(t *testing.T, ch <-chan string, name string) string {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not arrive", name)
		return ""
	}
}

func waitCode(t *testing.T, ch <-chan int, name string) int {
	t.Helper()
	select {
	case code := <-ch:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not complete", name)
		return 0
	}
}

// waitForRecordedLines waits for whole lines, unlike waitForFileLines which
// tokenizes on whitespace and would split recorded argv.
func waitForRecordedLines(t *testing.T, path string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			if len(lines) >= want {
				return lines
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("reading %s: %v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d launch records in %s", want, path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func parseLaunch(t *testing.T, line string) (uuid, args string) {
	t.Helper()
	uuid, args, ok := strings.Cut(line, "|")
	require.True(t, ok, "malformed launch record %q", line)
	return uuid, args
}

// replicaRouter builds a placement router whose model runs the fake
// llama-server on the primary upstream port and whose replica, when enabled,
// is moved to the replica upstream port.
func replicaRouter(t *testing.T, f *fakeLlamaServer, launches string, primary *gatedUpstream, replica *gatedUpstream, model config.ModelConfig) *Capacity {
	t.Helper()
	f.writeScript(t, fmt.Sprintf(
		"printf '%%s|%%s\\n' \"$CUDA_VISIBLE_DEVICES\" \"$*\" >> %q\nwhile :; do sleep 1; done\n",
		launches))

	conf := placementConf(f, primary.server.URL, model)
	primaryPort := loopbackPort(t, primary.server.URL)
	m := conf.Models["m"]
	m.Cmd = fmt.Sprintf("%q --port %d -m model.gguf", f.bin, primaryPort)
	conf.Models["m"] = m
	conf.StartPort = loopbackPort(t, replica.server.URL)
	return newPlacementCapacity(t, conf)
}

func TestRouterPlacement_ReplicaEndToEnd(t *testing.T) {
	primary := newGatedUpstream(t)
	replica := newGatedUpstream(t)
	primaryPort := loopbackPort(t, primary.server.URL)
	replicaPort := loopbackPort(t, replica.server.URL)

	f := newFakeLlamaServer(t)
	launches := filepath.Join(t.TempDir(), "launches.txt")
	model := config.ModelConfig{
		Placement:        &config.ModelPlacement{SingleMiB: 8000, MaxReplicas: 2, ReplicaQueueThreshold: 1},
		ConcurrencyLimit: 1,
		Aliases:          []string{"m-alias"},
	}
	r := replicaRouter(t, f, launches, primary, replica, model)

	// A occupies the primary process.
	aDone := serveAsync(r, "m")
	require.Equal(t, `{"model":"m"}`, waitString(t, primary.started, "A on primary"))

	// B, via an alias, finds the primary busy and starts the replica on GPU1.
	bDone := serveAsync(r, "m-alias")
	require.Equal(t, `{"model":"m-alias"}`, waitString(t, replica.started, "B on replica"))

	lines := waitForRecordedLines(t, launches, 2)
	require.Len(t, lines, 2)
	placementByPort := make(map[int]string, len(lines))
	for _, line := range lines {
		uuid, argv := parseLaunch(t, line)
		switch {
		case strings.Contains(argv, fmt.Sprintf("--port %d", primaryPort)):
			placementByPort[primaryPort] = uuid
		case strings.Contains(argv, fmt.Sprintf("--port %d", replicaPort)):
			placementByPort[replicaPort] = uuid
		default:
			t.Fatalf("launch %q does not target either configured upstream port", line)
		}
	}
	require.Equal(t, testGPU0, placementByPort[primaryPort])
	require.Equal(t, testGPU1, placementByPort[replicaPort])

	// Both copies are loaded and the second one is idle: the next request must
	// balance onto it instead of starting a third process.
	replica.unblock()
	require.Equal(t, http.StatusOK, waitCode(t, bDone, "B"))
	cDone := serveAsync(r, "m")
	require.Equal(t, `{"model":"m"}`, waitString(t, replica.started, "C on replica"))
	require.Equal(t, http.StatusOK, waitCode(t, cDone, "C"))
	require.Equal(t, int32(2), replica.served.Load())
	require.Equal(t, int32(1), primary.served.Load())

	// Public status is logical; the reconciliation view is physical.
	require.Equal(t, map[string]process.ProcessState{"m": process.StateReady}, r.RunningModels())
	require.Len(t, r.RunningStatus(), 1)
	physical := r.PlacementRunningModels()
	require.Equal(t, process.StateReady, physical["m"])
	require.Equal(t, process.StateReady, physical[scheduler.ReplicaKey("m")])
	require.Len(t, physical, 2)

	// The private replica key is not requestable and is not a visible model.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest(scheduler.ReplicaKey("m")))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.False(t, r.Handles(scheduler.ReplicaKey("m")))
	require.True(t, r.Handles("m"))
	require.Len(t, waitForRecordedLines(t, launches, 2), 2, "no third process")

	primary.unblock()
	require.Equal(t, http.StatusOK, waitCode(t, aDone, "A"))

	// With only the secondary loaded the public views still report the
	// logical model, while the physical view names only the replica.
	require.NoError(t, r.processes["m"].Stop(time.Second))
	require.Equal(t, map[string]process.ProcessState{"m": process.StateReady}, r.RunningModels())
	require.NotContains(t, r.RunningStatus(), scheduler.ReplicaKey("m"))
	physical = r.PlacementRunningModels()
	require.NotContains(t, physical, "m")
	require.Equal(t, process.StateReady, physical[scheduler.ReplicaKey("m")])
}

func TestRouterPlacement_ReplicaFailureKeepsPrimary(t *testing.T) {
	primary := newGatedUpstream(t)
	primary.healthy.Store(true)
	replica := newGatedUpstream(t)
	replicaPort := loopbackPort(t, replica.server.URL)

	f := newFakeLlamaServer(t)
	launches := filepath.Join(t.TempDir(), "launches.txt")
	// The replica child exits immediately; the primary child keeps running.
	f.writeScript(t, fmt.Sprintf(
		"printf '%%s|%%s\\n' \"$CUDA_VISIBLE_DEVICES\" \"$*\" >> %q\ncase \" $* \" in *\" --port %d \"*) exit 1;; esac\nwhile :; do sleep 1; done\n",
		launches, replicaPort))

	model := config.ModelConfig{
		Placement:        &config.ModelPlacement{SingleMiB: 8000, MaxReplicas: 2, ReplicaQueueThreshold: 1},
		ConcurrencyLimit: 1,
		Aliases:          []string{"m-alias"},
		CheckEndpoint:    "/health",
	}
	conf := placementConf(f, primary.server.URL, model)
	primaryPort := loopbackPort(t, primary.server.URL)
	m := conf.Models["m"]
	m.Cmd = fmt.Sprintf("%q --port %d -m model.gguf", f.bin, primaryPort)
	conf.Models["m"] = m
	conf.StartPort = replicaPort
	r := newPlacementCapacity(t, conf)

	aDone := serveAsync(r, "m")
	waitString(t, primary.started, "A on primary")

	bDone := serveAsync(r, "m-alias")
	lines := waitForRecordedLines(t, launches, 2)
	require.Len(t, lines, 2)
	require.Eventually(t, func() bool {
		replicaProcess := r.processes[scheduler.ReplicaKey("m")]
		return replicaProcess != nil && replicaProcess.State() == process.StateStopped
	}, 10*time.Second, 5*time.Millisecond, "replica launch should fail before releasing the primary")
	primary.unblock()
	require.Equal(t, http.StatusOK, waitCode(t, aDone, "A"))
	require.Equal(t, `{"model":"m-alias"}`, waitString(t, primary.started, "B retried on primary"))
	require.Equal(t, process.StateReady, r.processes["m"].State(), "primary must survive a replica failure")
	require.NotContains(t, r.PlacementRunningModels(), scheduler.ReplicaKey("m"))

	uuid, argv := parseLaunch(t, lines[1])
	require.Equal(t, testGPU1, uuid)
	require.Contains(t, argv, fmt.Sprintf("--port %d", replicaPort))

	require.Equal(t, http.StatusOK, waitCode(t, bDone, "B retried on primary"))

	cDone := serveAsync(r, "m")
	require.Equal(t, `{"model":"m"}`, waitString(t, primary.started, "C on primary"))
	require.Equal(t, http.StatusOK, waitCode(t, cDone, "C"))
}
