package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/require"
)

const (
	testGPU0 = "GPU-11111111-1111-1111-1111-111111111111"
	testGPU1 = "GPU-22222222-2222-2222-2222-222222222222"
)

func TestPlacementInferenceRequestClassifier(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/v1/chat/completions", true},
		{http.MethodPost, "/v1/audio/speech", true},
		{http.MethodGet, "/v1/realtime", true},
		{http.MethodPost, "/health", false},
		{http.MethodGet, "/props", false},
		{http.MethodGet, "/upstream/health", false},
		{http.MethodPost, "/upstream/v1/chat/completions", false},
		{http.MethodGet, "/v1/models", false},
		{http.MethodGet, "/v1/chat/completions", false},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			require.Equal(t, tc.want, placementInferenceRequest(req))
		})
	}
}

// fakeLlamaServer is a real local child process named llama-server. It records
// each launch and its effective argv/env, then idles until the router stops it.
type fakeLlamaServer struct {
	bin        string
	launchFile string
	argsFile   string
	envFile    string
}

func newFakeLlamaServer(t *testing.T) *fakeLlamaServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake llama-server uses a POSIX shell")
	}
	dir := t.TempDir()
	f := &fakeLlamaServer{
		bin:        filepath.Join(dir, "llama-server"),
		launchFile: filepath.Join(dir, "launch.txt"),
		argsFile:   filepath.Join(dir, "args.txt"),
		envFile:    filepath.Join(dir, "env.txt"),
	}
	f.runScript(t)
	return f
}

func (f *fakeLlamaServer) writeScript(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(f.bin, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("writing fake llama-server: %v", err)
	}
}

func (f *fakeLlamaServer) runScript(t *testing.T) {
	t.Helper()
	f.writeScript(t, fmt.Sprintf(
		"printf '%%s\\n' \"$@\" > %q\nenv | grep -E '^(CUDA_VISIBLE_DEVICES|FOO)=' > %q\nprintf 'run\\n' >> %q\nwhile :; do sleep 1; done\n",
		f.argsFile, f.envFile, f.launchFile))
}

func (f *fakeLlamaServer) failScript(t *testing.T) {
	t.Helper()
	f.writeScript(t, fmt.Sprintf("printf 'run\\n' >> %q\nexit 1\n", f.launchFile))
}

func placementTestGPUs() []config.PlacementGPU {
	return []config.PlacementGPU{
		{UUID: testGPU0, CapacityMiB: 24000, MarginMiB: 512},
		{UUID: testGPU1, CapacityMiB: 24000, MarginMiB: 512},
	}
}

// placementConf builds a capacity-router config whose single model "m" launches
// the fake llama-server. Callers adjust CheckEndpoint, Placement, aliases and
// filters on the model.
func placementConf(f *fakeLlamaServer, upstream string, model config.ModelConfig) config.Config {
	model.Cmd = fmt.Sprintf("%q -m model.gguf", f.bin)
	if model.Proxy == "" {
		model.Proxy = upstream
	}
	if model.CheckEndpoint == "" {
		model.CheckEndpoint = "none"
	}
	return config.Config{
		HealthCheckTimeout: 5,
		Models:             map[string]config.ModelConfig{"m": model},
		Routing: config.RoutingConfig{Router: config.RouterConfig{
			Use: "capacity",
			Settings: config.RouterSettings{Capacity: &config.CapacityConfig{
				Placement: &config.PlacementConfig{
					GPUs:                placementTestGPUs(),
					QueueTimeoutSeconds: 5,
					LoadMaxAgeSeconds:   5,
				},
			}},
		}},
	}
}

func newPlacementLogs(t *testing.T) *logmon.Group {
	t.Helper()
	logs := logmon.NewGroup(io.Discard, true, true, true)
	t.Cleanup(func() {
		for _, monitor := range []*logmon.Monitor{logs.ProxyLogs, logs.UpstreamLogs, logs.HttpLogs, logs.MuxLogs} {
			if closer, ok := any(monitor).(io.Closer); ok {
				closer.Close()
			}
		}
	})
	return logs
}

func newPlacementCapacity(t *testing.T, conf config.Config) *Capacity {
	t.Helper()
	r, err := NewCapacity(conf, newPlacementLogs(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Shutdown(time.Second) })
	return r
}

func serveAsync(r *Capacity, model string) <-chan int {
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, newRequest(model))
		done <- w.Code
	}()
	return done
}

func waitForFileLines(t *testing.T, path string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(path); err == nil {
			if lines := strings.Fields(string(data)); len(lines) >= want {
				return lines
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("reading %s: %v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lines in %s", want, path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func fileLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func fileEnvValues(t *testing.T, path, key string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var values []string
		if data, err := os.ReadFile(path); err == nil {
			for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				if value, ok := strings.CutPrefix(line, key+"="); ok {
					values = append(values, value)
				}
			}
			if len(values) > 0 {
				return values
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("reading %s: %v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s in %s", key, path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func requireArgValue(t *testing.T, argv []string, flag, want string) {
	t.Helper()
	for i, arg := range argv {
		if arg != flag {
			continue
		}
		require.Less(t, i+1, len(argv), "%q has no value in %q", flag, argv)
		require.Equal(t, want, argv[i+1], "%q value", flag)
		return
	}
	t.Fatalf("argv %q does not contain %q", argv, flag)
}

func requireNoArg(t *testing.T, argv []string, unwanted string) {
	t.Helper()
	require.NotContains(t, argv, unwanted)
}

func TestRouterPlacement_AliasConcurrentRequestsShareOneStart(t *testing.T) {
	f := newFakeLlamaServer(t)
	var served atomic.Int32
	bodies := make(chan map[string]any, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			served.Add(1)
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			bodies <- body
		}
		if strings.HasPrefix(r.URL.Path, "/v1/models") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	model := config.ModelConfig{
		// A single-GPU demand keeps this alias test on one launch; the
		// distributed launch is covered by
		// TestRouterPlacement_SplitRequestLaunchesOneDualProcess.
		Placement: &config.ModelPlacement{SingleMiB: 8000},
		Env:       []string{"FOO=bar"},
		Aliases:   []string{"m-alias-a", "m-alias-b"},
	}
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, model))

	ready := make(chan struct{})
	results := make(chan int, 2)
	for _, name := range []string{"m-alias-a", "m-alias-b"} {
		go func(name string) {
			<-ready
			w := httptest.NewRecorder()
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, name, name)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			results <- w.Code
		}(name)
	}
	close(ready)
	for range 2 {
		select {
		case code := <-results:
			require.Equal(t, http.StatusOK, code)
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent request did not complete")
		}
	}

	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1, "alias and canonical request must share one launch")
	require.Equal(t, int32(2), served.Load(), "both requests must reach the upstream")
	gotBodies := make(map[string]map[string]any, 2)
	for range 2 {
		select {
		case body := <-bodies:
			messages := body["messages"].([]any)
			message := messages[0].(map[string]any)
			gotBodies[message["content"].(string)] = body
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for both alias request bodies")
		}
	}
	for _, alias := range []string{"m-alias-a", "m-alias-b"} {
		body, ok := gotBodies[alias]
		require.True(t, ok, "request body for %s was lost or contaminated", alias)
		require.Equal(t, alias, body["model"])
	}

	require.Equal(t, []string{testGPU0}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))
	require.Contains(t, fileEnvValues(t, f.envFile, "FOO"), "bar")

	argv := fileLines(t, f.argsFile)
	requireArgValue(t, argv, "--gpu-layers", "all")
	requireArgValue(t, argv, "--fit", "off")
	requireArgValue(t, argv, "--split-mode", "none")
	requireNoArg(t, argv, "--tensor-split")
}

// A split-only placement sends one request through the real capacity router,
// launches exactly one child spanning both configured GPUs with the complete
// per-GPU vector, and serves the response. The request uses an alias.
func TestRouterPlacementResponseNamesServingInstance(t *testing.T) {
	f := newFakeLlamaServer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "m", w.Header().Get("X-Llama-Swap-Instance"))
	require.Equal(t, "GPU0", w.Header().Get("X-Llama-Swap-GPUs"))
}

func TestRouterPlacement_SplitRequestLaunchesOneDualProcess(t *testing.T) {
	f := newFakeLlamaServer(t)
	var served atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			served.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	model := config.ModelConfig{
		Placement: &config.ModelPlacement{SplitMiB: map[string]int64{testGPU0: 6000, testGPU1: 4000}},
		Aliases:   []string{"m-alias"},
	}
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, model))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m-alias"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, int32(1), served.Load(), "the request must reach the upstream")

	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1, "one split request must launch exactly one child")
	require.Equal(t, []string{testGPU0 + "," + testGPU1}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))

	argv := fileLines(t, f.argsFile)
	requireArgValue(t, argv, "--gpu-layers", "all")
	requireArgValue(t, argv, "--fit", "off")
	requireArgValue(t, argv, "--split-mode", "layer")
	requireArgValue(t, argv, "--tensor-split", fmt.Sprintf("%d,%d", int64(6000<<20), int64(4000<<20)))
}

func TestRouterPlacement_StartGateDeniesLoad(t *testing.T) {
	f := newFakeLlamaServer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, model))
	r.SetStartGate(func() error { return swaputil.ErrInferencePaused })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	_, err := os.Stat(f.launchFile)
	require.True(t, os.IsNotExist(err), "gate denial must not launch the child")
	require.Equal(t, process.StateStopped, r.processes["m"].State())

	r.SetStartGate(nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1)
}

func TestRouterPlacement_FailedLoadIsSettledAndRetried(t *testing.T) {
	f := newFakeLlamaServer(t)
	f.failScript(t)
	var health atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if health.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	model := config.ModelConfig{
		Placement:     &config.ModelPlacement{SingleMiB: 8000},
		CheckEndpoint: "/health",
	}
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, model))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.NotEqual(t, http.StatusOK, w.Code)
	require.Equal(t, process.StateStopped, r.processes["m"].State(), "failed load must not leave a child")
	require.Len(t, waitForFileLines(t, f.launchFile, 2), 2, "placement should retry once on the alternate GPU")

	health.Store(true)
	f.runScript(t)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 3), 3, "a failed load must release its resident for a later request")
}

func TestRouterPlacement_CancelledStartIsSettled(t *testing.T) {
	f := newFakeLlamaServer(t)
	var health atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if health.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer upstream.Close()

	model := config.ModelConfig{
		Placement:     &config.ModelPlacement{SingleMiB: 8000},
		CheckEndpoint: "/health",
	}
	conf := placementConf(f, upstream.URL, model)
	conf.HealthCheckTimeout = 30
	r := newPlacementCapacity(t, conf)

	request := serveAsync(r, "m")
	waitForFileLines(t, f.launchFile, 1)

	unloadDone := make(chan struct{})
	go func() {
		r.Unload(time.Second, "m")
		close(unloadDone)
	}()
	select {
	case <-unloadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("unload did not settle the starting child")
	}
	select {
	case code := <-request:
		require.NotEqual(t, http.StatusOK, code)
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete after unload")
	}
	require.Equal(t, process.StateStopped, r.processes["m"].State())

	health.Store(true)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 2), 2)
}

func TestRouterPlacement_ConstructorValidation(t *testing.T) {
	f := newFakeLlamaServer(t)
	logs := newPlacementLogs(t)

	t.Run("split only maps in configured GPU order", func(t *testing.T) {
		model := config.ModelConfig{Placement: &config.ModelPlacement{
			SplitMiB: map[string]int64{testGPU1: 4000, testGPU0: 6000},
		}}
		conf := placementConf(f, "http://127.0.0.1:1", model)
		gpus := placementGPUList(conf.Routing.Router.Settings.Capacity.Placement)
		placementConfig, err := newPlacementConfig(conf, gpus)
		require.NoError(t, err)
		request := placementConfig.Models["m"].Request
		require.Zero(t, request.Single)
		require.Equal(t, []int64{6000 << 20, 4000 << 20}, request.Split, "split bytes must follow the configured GPU order, not map order")
	})

	t.Run("model TTL and unload timeout reach placement scheduler", func(t *testing.T) {
		model := config.ModelConfig{Cmd: "/bin/echo m", UnloadAfter: 60, UnloadTimeout: 17, Placement: &config.ModelPlacement{SingleMiB: 8000}}
		conf := placementConf(f, "http://127.0.0.1:1", model)
		pc, err := newPlacementConfig(conf, placementGPUList(conf.Routing.Router.Settings.Capacity.Placement))
		require.NoError(t, err)
		require.Equal(t, 60*time.Second, pc.Models["m"].TTL)
		require.Equal(t, 17*time.Second, pc.Models["m"].UnloadTimeout)
	})

	t.Run("manual placement flag", func(t *testing.T) {
		model := config.ModelConfig{Cmd: "/bin/echo m", Placement: &config.ModelPlacement{SingleMiB: 8000}}
		conf := placementConf(f, "http://127.0.0.1:1", model)
		m := conf.Models["m"]
		m.Cmd += " --gpu-layers 20"
		conf.Models["m"] = m
		_, err := NewCapacity(conf, logs)
		require.ErrorContains(t, err, "integer >= 99")
	})
}

func TestRouterPlacement_SignatureIsOpaqueAndStable(t *testing.T) {
	model := config.ModelConfig{
		Cmd: "llama-server -m private-model.gguf",
		Env: []string{"API_KEY=super-secret"},
	}
	first, err := placementSignature(model)
	require.NoError(t, err)
	require.NotEmpty(t, first.Options)
	require.NotContains(t, first.Options, "private-model")
	require.NotContains(t, first.Options, "super-secret")

	same, err := placementSignature(model)
	require.NoError(t, err)
	require.Equal(t, first, same)

	changedEnv := model
	changedEnv.Env = []string{"API_KEY=another-secret"}
	second, err := placementSignature(changedEnv)
	require.NoError(t, err)
	require.NotEqual(t, first, second)

	changedCmd := model
	changedCmd.Cmd = "llama-server -m other.gguf"
	third, err := placementSignature(changedCmd)
	require.NoError(t, err)
	require.NotEqual(t, first, third)
}

func TestRouterPlacement_SignatureTracksGGUFPathNotFileContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qwen.gguf")
	require.NoError(t, os.WriteFile(path, []byte("first model"), 0600))
	model := config.ModelConfig{Cmd: fmt.Sprintf("llama-server -m %q", path)}
	first, err := placementSignature(model)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path, []byte("replacement model"), 0600))
	replaced, err := placementSignature(model)
	require.NoError(t, err)
	require.Equal(t, first, replaced)

	model.Cmd = fmt.Sprintf("llama-server -m %q", filepath.Join(filepath.Dir(path), "other.gguf"))
	changedPath, err := placementSignature(model)
	require.NoError(t, err)
	require.NotEqual(t, first, changedPath)
}

func TestRouterPlacement_QueueCapAndTimeoutReachScheduler(t *testing.T) {
	// Verify that capacity placement config values (queueTimeoutSeconds,
	// maxQueuedRequestsPerModel) are propagated to the scheduler's
	// PlacementConfig so that logicalLimit and deadline bookkeeping use
	// the global source of truth.
	capacity := &config.CapacityConfig{
		Placement: &config.PlacementConfig{
			GPUs: []config.PlacementGPU{
				{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24000, MarginMiB: 1000, ExternalMiB: 1000},
				{UUID: "GPU-22222222-2222-2222-2222-222222222222", CapacityMiB: 12000, MarginMiB: 500, ExternalMiB: 500},
			},
			QueueTimeoutSeconds:       45,
			LoadMaxAgeSeconds:         5,
			MaxQueuedRequestsPerModel: 2,
		},
	}
	gpus := placementGPUList(capacity.Placement)
	model := config.ModelConfig{Cmd: "echo m", Placement: &config.ModelPlacement{SingleMiB: 8000}}
	conf := config.Config{
		Models: map[string]config.ModelConfig{"m": model},
		Routing: config.RoutingConfig{
			Router: config.RouterConfig{
				Use: "capacity",
				Settings: config.RouterSettings{
					Capacity: capacity,
				},
			},
		},
	}
	placementConfig, err := newPlacementConfig(conf, gpus)
	require.NoError(t, err)
	require.Equal(t, 45*time.Second, placementConfig.QueueTimeout, "queueTimeoutSeconds must be propagated to scheduler")
	require.Equal(t, 2, placementConfig.MaxQueuedRequestsPerModel, "maxQueuedRequestsPerModel must be propagated to scheduler")
}

func TestRouterPlacement_GPUPlacement(t *testing.T) {
	b := &baseRouter{placementGPUs: []scheduler.GPU{
		{UUID: testGPU0, Rank: 0},
		{UUID: testGPU1, Rank: 1},
	}}

	got, err := b.gpuPlacement(scheduler.Decision{
		Action: scheduler.ActionLoad,
		Reason: scheduler.ReasonDirectSingle,
		GPUs:   []string{testGPU0},
		Vector: []int64{5 << 30, 0},
	})
	require.NoError(t, err)
	require.Equal(t, process.GPUPlacement{UUIDs: []string{testGPU0}, Bytes: []int64{5 << 30}}, got)

	for _, tc := range []struct {
		name string
		plan scheduler.Decision
		want string
	}{
		{
			name: "trailing bytes on unplanned GPU",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{testGPU0}, Vector: []int64{5 << 30, 1}},
			want: "unplanned GPU",
		},
		{
			name: "unknown GPU",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{"GPU-33333333-3333-3333-3333-333333333333"}, Vector: []int64{0, 0}},
			want: "unknown GPU",
		},
		{
			name: "zero bytes",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{testGPU0}, Vector: []int64{0, 0}},
			want: "reserves 0 bytes",
		},
		{
			name: "split",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{testGPU0, testGPU1}, Vector: []int64{1, 1}},
			want: "split placement",
		},
		{
			name: "victims",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{testGPU0}, Vector: []int64{1, 0}, Victims: []scheduler.Victim{{Instance: "other"}}},
			want: "victims",
		},
		{
			name: "vector length",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSingle, GPUs: []string{testGPU0}, Vector: []int64{1}},
			want: "entries",
		},
		{
			name: "not a load",
			plan: scheduler.Decision{Action: scheduler.ActionWait, Reason: scheduler.ReasonTemporaryCapacity},
			want: "not a load",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := b.gpuPlacement(tc.plan)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
