package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

const (
	testPlacementCapacityMiB = 24 * 1024
	testPlacementDemandMiB   = 8 * 1024
	testPlacementQueueLimit  = 5 * time.Second
)

type controlledPlacementProcess struct {
	*fakeProcess
	placements chan process.GPUPlacement
	headers    chan []string
	beforeLoad func(context.Context, process.GPUPlacement) error
}

func newControlledPlacementProcess(id string) *controlledPlacementProcess {
	return &controlledPlacementProcess{
		fakeProcess: newFakeProcess(id),
		placements:  make(chan process.GPUPlacement, 8),
		headers:     make(chan []string, 8),
	}
}

func (p *controlledPlacementProcess) EnsureReadyPlaced(ctx context.Context, timeout time.Duration, placement process.GPUPlacement) error {
	p.placements <- placement
	if p.beforeLoad != nil {
		if err := p.beforeLoad(ctx, placement); err != nil {
			return err
		}
	}
	return p.fakeProcess.EnsureReady(ctx, timeout)
}

func (p *controlledPlacementProcess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.headers <- r.Header.Values(contextTokensHeader)
	p.fakeProcess.ServeHTTP(w, r)
}

type placementHTTPResult struct {
	code int
}

func servePlacementAsync(r *Capacity, req *http.Request) <-chan placementHTTPResult {
	done := make(chan placementHTTPResult, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		done <- placementHTTPResult{code: w.Code}
	}()
	return done
}

func newControlledPlacementCapacity(t *testing.T, models map[string]config.ModelConfig, gpuCount int, capacityMiB int64) (*Capacity, map[string]*controlledPlacementProcess) {
	t.Helper()
	require.GreaterOrEqual(t, gpuCount, 1)
	require.LessOrEqual(t, gpuCount, 2)

	gpuIDs := []string{testGPU0, testGPU1}
	gpus := make([]config.PlacementGPU, gpuCount)
	for i := range gpus {
		gpus[i] = config.PlacementGPU{UUID: gpuIDs[i], CapacityMiB: capacityMiB}
	}

	for id, model := range models {
		if model.Cmd == "" {
			model.Cmd = fmt.Sprintf("echo %s", id)
		}
		if model.Placement == nil {
			model.Placement = &config.ModelPlacement{SingleMiB: testPlacementDemandMiB}
		}
		models[id] = model
	}
	capacity := &config.CapacityConfig{
		Placement: &config.PlacementConfig{
			GPUs:                gpus,
			QueueTimeoutSeconds: int(testPlacementQueueLimit / time.Second),
			LoadMaxAgeSeconds:   5,
		},
	}
	conf := config.Config{
		HealthCheckTimeout: int(testPlacementQueueLimit / time.Second),
		Models:             models,
		Routing: config.RoutingConfig{Router: config.RouterConfig{
			Use:      "capacity",
			Settings: config.RouterSettings{Capacity: capacity},
		}},
	}

	logs := newPlacementLogs(t)
	processes := make(map[string]process.Process, len(models))
	fakes := make(map[string]*controlledPlacementProcess, len(models))
	for id := range models {
		fake := newControlledPlacementProcess(id)
		processes[id] = fake
		fakes[id] = fake
	}
	planner := &capacitySwapper{capacity: capacity, models: models, logger: logs.ProxyLogs}
	b, err := newBaseRouter("test-capacity", conf, processes, logs.ProxyLogs, planner)
	require.NoError(t, err)

	placementGPUs := placementGPUList(capacity.Placement)
	placementConfig, err := newPlacementConfig(conf, placementGPUs)
	require.NoError(t, err)
	fifo, ok := b.schedule.(*scheduler.FIFO)
	require.True(t, ok)
	gpuSnapshot := placementConfig.GPUs
	driverSource := &placementDriverSource{base: gpuSnapshot, query: func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error) {
		var observed []hw.NvidiaPlacementGPU
		for _, gpu := range gpuSnapshot() {
			observed = append(observed, hw.NvidiaPlacementGPU{UUID: gpu.UUID, TotalMiB: gpu.Capacity / (1 << 20), SampledAt: time.Now()})
		}
		return observed, nil
	}}
	driverSource.instanceIDs = func() map[int]string { return nil }
	placementConfig.InstanceMemory = driverSource.InstanceMemory
	placementConfig.GPUs = func() []scheduler.GPU {
		gpus := gpuSnapshot()
		if driverSource.started.Load() {
			gpus = driverSource.GPUs()
		}
		if monitor := b.gpuMonitor.Load(); monitor != nil {
			offline := monitor.Snapshot()
			for i := range gpus {
				gpus[i].Offline = offline[gpus[i].UUID]
				gpus[i].Suspect = monitor.Suspect(gpus[i].UUID)
			}
		}
		return gpus
	}
	placementConfig.GPUStartBlocked = b.gpuStartBlocked
	require.NoError(t, fifo.EnablePlacement(placementConfig))
	b.placementGPUs = placementGPUs
	b.testProcessed = make(chan struct{}, 64)
	go b.run()

	r := &Capacity{baseRouter: b, driverSource: driverSource}
	t.Cleanup(func() {
		for _, fake := range fakes {
			releaseFakeBlock(fake.serveBlock)
			releaseFakeBlock(fake.stopBlock)
		}
		if !b.shuttingDown.Load() {
			if err := b.Shutdown(time.Second); err != nil {
				t.Errorf("shutting down test router: %v", err)
			}
		}
	})
	return r, fakes
}

func TestRouterPlacement_OfflineGPUStopsOnlyAffectedInstanceAndReturns503(t *testing.T) {
	models := map[string]config.ModelConfig{
		"lost":     {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, Policy: &config.ManualPlacementPolicy{Mode: "force", GPUs: []string{testGPU0}}}},
		"survivor": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, Policy: &config.ManualPlacementPolicy{Mode: "force", GPUs: []string{testGPU1}}}},
	}
	r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementCapacityMiB)
	lost, survivor := processes["lost"], processes["survivor"]
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state")
	require.NoError(t, os.WriteFile(statePath, []byte("online"), 0600))
	script := `#!/bin/sh
if [ "$1" != -i ]; then
  echo 'Unable to determine the device handle for GPU1: 0000:04:00.0: Unknown Error' >&2
  exit 1
fi
case "$2" in
  "$NVIDIA_GPU0") if [ "$(cat "$NVIDIA_FAKE_STATE")" = lost ]; then exit 1; fi; echo "$2"; exit 0 ;;
  "$NVIDIA_GPU1") echo "$2"; exit 0 ;;
esac
exit 2
`
	bin := filepath.Join(dir, "nvidia-smi")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NVIDIA_FAKE_STATE", statePath)
	t.Setenv("NVIDIA_GPU0", testGPU0)
	t.Setenv("NVIDIA_GPU1", testGPU1)
	monitor := newGPUInventoryMonitor([]string{testGPU0, testGPU1}, func(ctx context.Context) (map[string]gpuProbeStatus, bool, error) {
		return probeConfiguredNvidiaDetailed(ctx, []string{testGPU0, testGPU1})
	})
	r.gpuMonitor.Store(monitor)
	_, err := monitor.Poll(context.Background())
	require.NoError(t, err)
	for _, item := range []struct {
		id   string
		proc *controlledPlacementProcess
		gpu  string
	}{
		{"lost", lost, testGPU0}, {"survivor", survivor, testGPU1},
	} {
		done := servePlacementAsync(r, newRequest(item.id))
		require.Equal(t, []string{item.gpu}, waitPlacementPlan(t, item.proc).UUIDs)
		item.proc.markReady()
		require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
	}
	require.NoError(t, os.WriteFile(statePath, []byte("lost"), 0600))
	changed, err := monitor.Poll(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	_, err = monitor.Poll(context.Background()) // a second explicit device error confirms OFFLINE
	require.NoError(t, err)
	fifo := r.schedule.(*scheduler.FIFO)
	require.NoError(t, r.runControl(t.Context(), fifo.OnPlacementInventoryChanged))
	require.Eventually(t, func() bool { return lost.State() == process.StateStopped }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, process.StateReady, survivor.State(), "the other GPU's process must stay resident")
	result := servePlacementAsync(r, newRequest("lost"))
	require.Equal(t, http.StatusServiceUnavailable, waitPlacementHTTPFor(t, result, 7*time.Second).code)
}

func TestRouterPlacement_SuspectDuringStateStartingLetsLoadFinish(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake nvidia-smi uses a POSIX shell")
	}
	models := map[string]config.ModelConfig{
		"lost": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, Policy: &config.ManualPlacementPolicy{Mode: "force", GPUs: []string{testGPU0}}}},
	}
	r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementCapacityMiB)
	lost := processes["lost"]
	loadRelease := make(chan struct{})
	lost.beforeLoad = func(ctx context.Context, _ process.GPUPlacement) error {
		lost.fakeProcess.setState(process.StateStarting)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-loadRelease:
			return nil
		}
	}
	var probeOnline atomic.Bool
	probeOnline.Store(true)
	monitor := newGPUInventoryMonitor([]string{testGPU0, testGPU1}, func(context.Context) (map[string]gpuProbeStatus, bool, error) {
		present := map[string]bool{testGPU1: true}
		if probeOnline.Load() {
			present[testGPU0] = true
		}
		return gpuProbeStatuses(present), true, nil
	})
	r.gpuMonitor.Store(monitor)
	_, err := monitor.Poll(context.Background())
	require.NoError(t, err)
	done := servePlacementAsync(r, newRequest("lost"))
	require.Equal(t, []string{testGPU0}, waitPlacementPlan(t, lost).UUIDs)
	require.Eventually(t, func() bool { return lost.State() == process.StateStarting }, time.Second, time.Millisecond)
	probeOnline.Store(false)
	changed, err := monitor.Poll(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	fifo := r.schedule.(*scheduler.FIFO)
	require.NoError(t, r.runControl(t.Context(), fifo.OnPlacementInventoryChanged))
	require.Equal(t, process.StateStarting, lost.State(), "a SUSPECT GPU must not cancel an in-flight load")
	lost.fakeProcess.setState(process.StateReady)
	close(loadRelease)
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
}

func TestRouterPlacement_SuspectAtStartRequeuesUntilProbeRecovers(t *testing.T) {
	models := map[string]config.ModelConfig{
		"forced": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, Policy: &config.ManualPlacementPolicy{Mode: "force", GPUs: []string{testGPU0}}}},
	}
	r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementCapacityMiB)
	p := processes["forced"]
	var probeOnline atomic.Bool
	probeOnline.Store(true)
	monitor := newGPUInventoryMonitor([]string{testGPU0, testGPU1}, func(context.Context) (map[string]gpuProbeStatus, bool, error) {
		present := map[string]bool{testGPU1: true}
		if probeOnline.Load() {
			present[testGPU0] = true
		}
		statuses := gpuProbeStatuses(present)
		if !probeOnline.Load() {
			statuses[testGPU0] = gpuProbeTimeout
		}
		return statuses, true, nil
	})
	r.gpuMonitor.Store(monitor)
	_, err := monitor.Poll(context.Background())
	require.NoError(t, err)

	probeOnline.Store(false)
	_, err = monitor.Poll(context.Background())
	require.NoError(t, err)
	require.True(t, monitor.Suspect(testGPU0))
	done := servePlacementAsync(r, newRequest("forced"))
	select {
	case result := <-done:
		t.Fatalf("suspect GPU returned HTTP %d instead of waiting", result.code)
	case plan := <-p.placements:
		t.Fatalf("started a load on a suspect GPU: %+v", plan)
	case <-time.After(100 * time.Millisecond):
	}
	probeOnline.Store(true)
	_, err = monitor.Poll(context.Background())
	require.NoError(t, err)
	fifo := r.schedule.(*scheduler.FIFO)
	require.NoError(t, r.runControl(t.Context(), fifo.OnPlacementInventoryChanged))
	select {
	case plan := <-p.placements:
		require.Equal(t, []string{testGPU0}, plan.UUIDs)
	case <-time.After(time.Second):
		t.Fatal("healthy GPU did not start a new placement")
	}
	p.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
}

func TestRouterPlacement_ThreeGPUStartFailuresOpenPerModelCircuit(t *testing.T) {
	models := map[string]config.ModelConfig{
		"m": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, Policy: &config.ManualPlacementPolicy{Mode: "force", GPUs: []string{testGPU0}}}},
	}
	r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementCapacityMiB)
	p := processes["m"]
	p.fakeProcess.ensureErr = errors.New("synthetic llama-server startup failure")
	for i := 1; i <= 3; i++ {
		done := servePlacementAsync(r, newRequest("m"))
		require.Equal(t, []string{testGPU0}, waitPlacementPlan(t, p).UUIDs)
		require.NotEqual(t, http.StatusOK, waitPlacementHTTP(t, done).code)
	}
	require.Eventually(t, func() bool { return r.gpuStartBlocked("m", testGPU0) }, time.Second, time.Millisecond)
	done := servePlacementAsync(r, newRequest("m"))
	require.Equal(t, http.StatusServiceUnavailable, waitPlacementHTTP(t, done).code)
	select {
	case plan := <-p.placements:
		t.Fatalf("circuit-open request attempted another start on %v", plan.UUIDs)
	default:
	}
}

func releaseFakeBlock(block chan struct{}) {
	if block == nil {
		return
	}
	select {
	case <-block:
	default:
		close(block)
	}
}

func waitPlacementPlan(t *testing.T, p *controlledPlacementProcess) process.GPUPlacement {
	t.Helper()
	select {
	case plan := <-p.placements:
		return plan
	case <-time.After(5 * time.Second):
		t.Fatal("process did not receive a placement plan")
		return process.GPUPlacement{}
	}
}

func waitPlacementHTTP(t *testing.T, done <-chan placementHTTPResult) placementHTTPResult {
	return waitPlacementHTTPFor(t, done, 5*time.Second)
}

func waitPlacementHTTPFor(t *testing.T, done <-chan placementHTTPResult, timeout time.Duration) placementHTTPResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(timeout):
		t.Fatal("HTTP request did not complete")
		return placementHTTPResult{}
	}
}

func placementStatus(t *testing.T, r *Capacity) scheduler.ManualPlacementStatus {
	t.Helper()
	status, err := r.PlacementStatus(t.Context())
	require.NoError(t, err)
	return status
}

func placementGPURequest(model, value string) *http.Request {
	req := newRequest(model)
	req.Header.Set(placementGPUHeader, value)
	return contextOverrideIdentity(req, auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagGPU))
}

func requireWithinGPUBudget(t *testing.T, status scheduler.ManualPlacementStatus) {
	t.Helper()
	for _, gpu := range status.GPUs {
		require.NotNil(t, gpu.Used)
		require.NotNil(t, gpu.Reserved)
		require.LessOrEqual(t, *gpu.Used, gpu.Capacity, "GPU %s used more than its capacity", gpu.UUID)
		require.LessOrEqual(t, *gpu.Reserved, gpu.Capacity, "GPU %s reserved more than its capacity", gpu.UUID)
	}
}

func TestRouterPlacement_AvailableCapacityWithNoResidentsStartsRequest(t *testing.T) {
	models := map[string]config.ModelConfig{"m": {}}
	r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementDemandMiB)
	p := processes["m"]

	done := servePlacementAsync(r, newRequest("m"))
	plan := waitPlacementPlan(t, p)
	require.Equal(t, []string{testGPU0}, plan.UUIDs)
	require.Equal(t, int64(testPlacementDemandMiB)<<20, plan.Bytes[0])

	p.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
	require.EqualValues(t, 1, p.serveCalls.Load())
	status := placementStatus(t, r)
	require.Len(t, status.Instances, 1)
	require.Equal(t, "ready", string(status.Instances[0].State))
}

func TestRouterPlacement_GPUForceAndSplitWithIdleOtherGPUCopy(t *testing.T) {
	t.Run("force leaves unrelated idle GPU copy resident", func(t *testing.T) {
		models := map[string]config.ModelConfig{
			"other":  {},
			"target": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB}},
		}
		r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementCapacityMiB)
		other, target := processes["other"], processes["target"]

		firstReq := placementGPURequest("other", "force:"+testGPU1)
		firstDone := servePlacementAsync(r, firstReq)
		require.Equal(t, []string{testGPU1}, waitPlacementPlan(t, other).UUIDs)
		other.markReady()
		require.Equal(t, http.StatusOK, waitPlacementHTTP(t, firstDone).code)

		req := placementGPURequest("target", "force:"+testGPU0)
		done := servePlacementAsync(r, req)
		require.Equal(t, []string{testGPU0}, waitPlacementPlan(t, target).UUIDs)
		require.Equal(t, process.StateReady, other.State(), "an idle copy outside the forced GPU must remain resident")
		target.markReady()
		require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
		require.Empty(t, req.Header.Values(placementGPUHeader), "the control header must be consumed")
		requireWithinGPUBudget(t, placementStatus(t, r))
	})

	t.Run("split evicts an idle copy on a required GPU", func(t *testing.T) {
		models := map[string]config.ModelConfig{
			"other": {},
			"target": {Placement: &config.ModelPlacement{SplitMiB: map[string]int64{
				testGPU0: testPlacementDemandMiB / 2,
				testGPU1: testPlacementDemandMiB / 2,
			}}},
		}
		r, processes := newControlledPlacementCapacity(t, models, 2, testPlacementDemandMiB)
		other, target := processes["other"], processes["target"]

		firstDone := servePlacementAsync(r, placementGPURequest("other", "force:"+testGPU1))
		require.Equal(t, []string{testGPU1}, waitPlacementPlan(t, other).UUIDs)
		other.markReady()
		require.Equal(t, http.StatusOK, waitPlacementHTTP(t, firstDone).code)

		done := servePlacementAsync(r, placementGPURequest("target", "split:"+testGPU0+","+testGPU1))
		plan := waitPlacementPlan(t, target)
		require.Equal(t, []string{testGPU0, testGPU1}, plan.UUIDs)
		require.Equal(t, []int64{
			int64(testPlacementDemandMiB/2) << 20,
			int64(testPlacementDemandMiB/2) << 20,
		}, plan.Bytes)
		require.Equal(t, process.StateStopped, other.State(), "the idle copy on a required split GPU must be evicted")
		target.markReady()
		require.Equal(t, http.StatusOK, waitPlacementHTTP(t, done).code)
		requireWithinGPUBudget(t, placementStatus(t, r))
	})
}

func TestRouterPlacement_ContextOverrideThenNormalRequest(t *testing.T) {
	models := map[string]config.ModelConfig{
		"m": {Placement: &config.ModelPlacement{SingleMiB: testPlacementDemandMiB, MaxContextTokens: 65536}},
	}
	r, processes := newControlledPlacementCapacity(t, models, 1, testPlacementCapacityMiB)
	p := processes["m"]

	override := placementContextGrantedRequest("m", "16384")
	first := servePlacementAsync(r, override)
	require.Equal(t, 16384, waitPlacementPlan(t, p).Context)
	p.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, first).code)
	require.Empty(t, override.Header.Values(contextTokensHeader))
	require.Empty(t, <-p.headers, "the context control header must not reach the process")

	normal := newRequest("m")
	second := servePlacementAsync(r, normal)
	require.Zero(t, waitPlacementPlan(t, p).Context, "normal requests must use the configured context")
	p.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, second).code)
	require.Empty(t, normal.Header.Values(contextTokensHeader))
	require.Empty(t, <-p.headers)
	require.EqualValues(t, 2, p.serveCalls.Load())
}

func TestRouterPlacement_ClientCancellationWhileQueued(t *testing.T) {
	models := map[string]config.ModelConfig{"blocker": {}, "target": {}}
	r, processes := newControlledPlacementCapacity(t, models, 1, testPlacementDemandMiB)
	blocker, target := processes["blocker"], processes["target"]
	blocker.serveBlock = make(chan struct{})
	releaseServe := func() { releaseFakeBlock(blocker.serveBlock) }
	t.Cleanup(releaseServe)

	first := servePlacementAsync(r, newRequest("blocker"))
	waitPlacementPlan(t, blocker)
	blocker.markReady()
	waitSignal(t, blocker.serveStarted, "blocker inference")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queued := servePlacementAsync(r, newRequestCtx(ctx, "target"))
	_ = placementStatus(t, r)
	cancel()
	waitPlacementHTTP(t, queued)
	_ = placementStatus(t, r)

	releaseServe()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, first).code)
	_ = placementStatus(t, r)
	select {
	case <-target.runStarted:
		t.Fatal("cancelled queued request started its process")
	default:
	}
}

func TestRouterPlacement_ClientCancellationDuringLoad(t *testing.T) {
	r, processes := newControlledPlacementCapacity(t, map[string]config.ModelConfig{"m": {}}, 1, testPlacementCapacityMiB)
	p := processes["m"]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := servePlacementAsync(r, newRequestCtx(ctx, "m"))
	waitPlacementPlan(t, p)
	waitProcessed(t, r.testProcessed, 1)
	cancel()
	waitPlacementHTTP(t, done)
	waitProcessed(t, r.testProcessed, 1)
	require.Equal(t, process.StateStarting, p.State())
	p.markReady()
	waitProcessed(t, r.testProcessed, 1)
	require.Zero(t, p.serveCalls.Load(), "the cancelled request must not reach the process")
	requireWithinGPUBudget(t, placementStatus(t, r))
}

func TestRouterPlacement_ClientCancellationDuringEviction(t *testing.T) {
	models := map[string]config.ModelConfig{"blocker": {}, "target": {}}
	r, processes := newControlledPlacementCapacity(t, models, 1, testPlacementDemandMiB)
	blocker, target := processes["blocker"], processes["target"]
	blocker.serveBlock = make(chan struct{})
	blocker.stopBlock = make(chan struct{})
	releaseServe := func() {
		releaseFakeBlock(blocker.serveBlock)
		releaseFakeBlock(blocker.stopBlock)
	}
	t.Cleanup(releaseServe)

	first := servePlacementAsync(r, newRequest("blocker"))
	waitPlacementPlan(t, blocker)
	waitProcessed(t, r.testProcessed, 1)
	blocker.markReady()
	waitProcessed(t, r.testProcessed, 1)
	waitSignal(t, blocker.serveStarted, "blocker inference")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queued := servePlacementAsync(r, newRequestCtx(ctx, "target"))
	waitProcessed(t, r.testProcessed, 1)
	_ = placementStatus(t, r)

	releaseFakeBlock(blocker.serveBlock)
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, first).code)
	waitSignal(t, blocker.stopStarted, "blocker eviction")
	cancel()
	releaseFakeBlock(blocker.stopBlock)

	waitPlacementHTTP(t, queued)
	waitProcessed(t, r.testProcessed, 1)
	require.EqualValues(t, 0, target.serveCalls.Load(), "the cancelled request must not be dispatched")
	status := placementStatus(t, r)
	require.Equal(t, process.StateStopped, blocker.State())
	require.Equal(t, process.StateStopped, target.State())
	requireWithinGPUBudget(t, status)
	require.Zero(t, *status.GPUs[0].Used)
}

func TestRouterPlacement_LoadFailureReleasesCapacityForWaitingRequest(t *testing.T) {
	models := map[string]config.ModelConfig{"failing": {}, "waiting": {}}
	r, processes := newControlledPlacementCapacity(t, models, 1, testPlacementDemandMiB)
	failing, waiting := processes["failing"], processes["waiting"]
	failLoad := make(chan error, 1)
	failing.beforeLoad = func(ctx context.Context, _ process.GPUPlacement) error {
		select {
		case err := <-failLoad:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	first := servePlacementAsync(r, newRequest("failing"))
	waitPlacementPlan(t, failing)
	waitingDone := servePlacementAsync(r, newRequest("waiting"))
	_ = placementStatus(t, r)
	failLoad <- errors.New("controlled load failure")

	require.NotEqual(t, http.StatusOK, waitPlacementHTTP(t, first).code)
	require.Equal(t, []string{testGPU0}, waitPlacementPlan(t, waiting).UUIDs)
	waiting.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, waitingDone).code)
	require.EqualValues(t, 1, waiting.serveCalls.Load())
}

func TestRouterPlacement_VRAMAccountingStaysWithinBudgetAndClearsAfterUnload(t *testing.T) {
	models := map[string]config.ModelConfig{"first": {}, "second": {}}
	r, processes := newControlledPlacementCapacity(t, models, 1, 12*1024)
	first, second := processes["first"], processes["second"]
	first.serveBlock = make(chan struct{})
	releaseServe := func() { releaseFakeBlock(first.serveBlock) }
	t.Cleanup(releaseServe)

	firstDone := servePlacementAsync(r, newRequest("first"))
	waitPlacementPlan(t, first)
	first.markReady()
	waitSignal(t, first.serveStarted, "first inference")
	requireWithinGPUBudget(t, placementStatus(t, r))

	secondDone := servePlacementAsync(r, newRequest("second"))
	requireWithinGPUBudget(t, placementStatus(t, r))
	select {
	case <-second.runStarted:
		t.Fatal("second process started before the first active process drained")
	default:
	}

	releaseServe()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, firstDone).code)
	secondPlan := waitPlacementPlan(t, second)
	require.Equal(t, []string{testGPU0}, secondPlan.UUIDs)
	requireWithinGPUBudget(t, placementStatus(t, r))
	second.markReady()
	require.Equal(t, http.StatusOK, waitPlacementHTTP(t, secondDone).code)
	requireWithinGPUBudget(t, placementStatus(t, r))

	r.Unload(time.Second, "second")
	status := placementStatus(t, r)
	requireWithinGPUBudget(t, status)
	require.Len(t, status.GPUs, 1)
	require.Zero(t, *status.GPUs[0].Used)
	require.Zero(t, *status.GPUs[0].Reserved)
}
