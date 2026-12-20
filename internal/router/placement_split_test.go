package router

import (
	"context"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

const testGPU2 = "GPU-33333333-3333-3333-3333-333333333333"

func TestRouterPlacement_SplitMappingFollowsConfiguredOrder(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{
		SingleMiB: 12000,
		SplitMiB:  map[string]int64{testGPU1: 5000, testGPU0: 7000},
	}}
	conf := placementConf(f, "http://127.0.0.1:1", model)
	gpus := placementGPUList(conf.Routing.Router.Settings.Capacity.Placement)
	placementConfig, err := newPlacementConfig(conf, gpus)
	require.NoError(t, err)

	request := placementConfig.Models["m"].Request
	require.Equal(t, int64(12000)<<20, request.Single)
	require.Equal(t, []int64{7000 << 20, 5000 << 20}, request.Split, "split bytes must follow the configured GPU order")
}

func TestRouterPlacement_ManualSplitCommandSelectsSplitPlacement(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{
		Cmd: "llama-server -m model.gguf --split-mode tensor",
		Placement: &config.ModelPlacement{
			SingleMiB: 12000,
			SplitMiB:  map[string]int64{testGPU1: 5000, testGPU0: 7000},
		},
	}
	conf := placementConf(f, "http://127.0.0.1:1", model)
	conf.Models["m"] = model
	placementConfig, err := newPlacementConfig(conf, placementGPUList(conf.Routing.Router.Settings.Capacity.Placement))
	require.NoError(t, err)
	policy := placementConfig.Models["m"].Policy
	require.Equal(t, "split", policy.Mode)
	require.Equal(t, []string{testGPU0, testGPU1}, policy.GPUs)
}

func TestRouterPlacement_SplitMappingRejectsInvalidEntries(t *testing.T) {
	f := newFakeLlamaServer(t)
	for _, tc := range []struct {
		name  string
		split map[string]int64
		want  string
	}{
		{name: "unknown GPU", split: map[string]int64{testGPU0: 1, testGPU2: 1}, want: "unknown GPU"},
		{name: "zero bytes", split: map[string]int64{testGPU0: 0, testGPU1: 1}, want: "positive"},
		{name: "negative bytes", split: map[string]int64{testGPU0: -1, testGPU1: 1}, want: "positive"},
		{name: "overflow", split: map[string]int64{testGPU0: math.MaxInt64/(1<<20) + 1, testGPU1: 1}, want: "overflows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := config.ModelConfig{Placement: &config.ModelPlacement{SplitMiB: tc.split}}
			conf := placementConf(f, "http://127.0.0.1:1", model)
			gpus := placementGPUList(conf.Routing.Router.Settings.Capacity.Placement)
			_, err := newPlacementConfig(conf, gpus)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// splitPlacementRouter is a three-GPU, heterogeneous inventory in configured
// order: the middle GPU (testGPU0) is deliberately not the first or last.
func splitPlacementRouter() *baseRouter {
	return &baseRouter{placementGPUs: []scheduler.GPU{
		{UUID: testGPU2, Rank: 0, Capacity: 24 << 30},
		{UUID: testGPU0, Rank: 1, Capacity: 48 << 30},
		{UUID: testGPU1, Rank: 2, Capacity: 80 << 30},
	}}
}

func TestRouterPlacement_GPUPlacementSplitSubset(t *testing.T) {
	got, err := splitPlacementRouter().gpuPlacement(scheduler.Decision{
		Action: scheduler.ActionLoad,
		Reason: scheduler.ReasonDirectSplit,
		GPUs:   []string{testGPU2, testGPU1},
		Vector: []int64{3 << 30, 0, 7 << 30},
	})
	require.NoError(t, err)
	require.Equal(t, process.GPUPlacement{
		UUIDs: []string{testGPU2, testGPU1},
		Bytes: []int64{3 << 30, 7 << 30},
	}, got, "a split subset must keep configured GPU order and drop zero entries")
}

func TestRouterPlacement_GPUPlacementSplitInvalidPlans(t *testing.T) {
	b := splitPlacementRouter()
	load := func(reason scheduler.Reason, gpus []string, vector []int64) scheduler.Decision {
		return scheduler.Decision{Action: scheduler.ActionLoad, Reason: reason, GPUs: gpus, Vector: vector}
	}
	for _, tc := range []struct {
		name string
		plan scheduler.Decision
		want string
	}{
		{
			name: "GPUs out of configured order",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU1, testGPU2}, []int64{3 << 30, 0, 7 << 30}),
			want: "configured order",
		},
		{
			name: "missing positive GPU",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2}, []int64{3 << 30, 0, 7 << 30}),
			want: "configured order",
		},
		{
			name: "listed GPU has zero bytes",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2, testGPU0, testGPU1}, []int64{3 << 30, 0, 7 << 30}),
			want: "configured order",
		},
		{
			name: "duplicate GPU",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2, testGPU2}, []int64{3 << 30, 0, 7 << 30}),
			want: "more than once",
		},
		{
			name: "unknown GPU",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2, "GPU-99999999-9999-9999-9999-999999999999"}, []int64{3 << 30, 0, 7 << 30}),
			want: "unknown GPU",
		},
		{
			name: "incomplete vector",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2, testGPU1}, []int64{3 << 30, 7 << 30}),
			want: "entries",
		},
		{
			name: "negative bytes",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2, testGPU1}, []int64{3 << 30, -1, 7 << 30}),
			want: "negative",
		},
		{
			name: "single positive entry",
			plan: load(scheduler.ReasonDirectSplit, []string{testGPU2}, []int64{3 << 30, 0, 0}),
			want: "at least two",
		},
		{
			name: "victims",
			plan: scheduler.Decision{Action: scheduler.ActionLoad, Reason: scheduler.ReasonDirectSplit, GPUs: []string{testGPU2, testGPU1}, Vector: []int64{3 << 30, 0, 7 << 30}, Victims: []scheduler.Victim{{Instance: "other"}}},
			want: "victims",
		},
		{
			name: "evict reason",
			plan: load(scheduler.ReasonEvictSplit, []string{testGPU2, testGPU1}, []int64{3 << 30, 0, 7 << 30}),
			want: "not supported",
		},
		{
			name: "single reason with split GPUs",
			plan: load(scheduler.ReasonDirectSingle, []string{testGPU2, testGPU1}, []int64{3 << 30, 0, 7 << 30}),
			want: "split placement",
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

// newSplitTestRouter builds a baseRouter around one real local process without
// a scheduler run loop. Swap completions land in a buffered channel so
// StartPlacement can be exercised as an explicit seam.
func newSplitTestRouter(t *testing.T, proc process.Process) *baseRouter {
	t.Helper()
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	t.Cleanup(shutdownCancel)
	return &baseRouter{
		name:          "test",
		config:        config.Config{HealthCheckTimeout: 5},
		processes:     map[string]process.Process{"m": proc},
		logger:        newPlacementLogs(t).ProxyLogs,
		placementGPUs: []scheduler.GPU{{UUID: testGPU0, Rank: 0}, {UUID: testGPU1, Rank: 1}},
		shutdownCtx:   shutdownCtx,
		shutdownFn:    shutdownCancel,
		swapDoneCh:    make(chan scheduler.SwapDone, 1),
	}
}

func newSplitTestProcess(t *testing.T, f *fakeLlamaServer) process.Process {
	t.Helper()
	logs := newPlacementLogs(t)
	model := config.ModelConfig{
		Cmd:           fmt.Sprintf("%q -m model.gguf", f.bin),
		Proxy:         "http://127.0.0.1:1",
		CheckEndpoint: "none",
	}
	parentCtx, parentCancel := context.WithCancel(context.Background())
	t.Cleanup(parentCancel)
	proc, err := process.New(parentCtx, "m", model, logmon.NewWriter(logs.UpstreamLogs), logs.ProxyLogs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proc.Stop(time.Second) })
	return proc
}

func waitSwapDone(t *testing.T, b *baseRouter) scheduler.SwapDone {
	t.Helper()
	select {
	case done := <-b.swapDoneCh:
		return done
	case <-time.After(10 * time.Second):
		t.Fatal("placement load did not report completion")
		return scheduler.SwapDone{}
	}
}

func TestRouterPlacement_StartPlacementSplitLaunch(t *testing.T) {
	f := newFakeLlamaServer(t)
	b := newSplitTestRouter(t, newSplitTestProcess(t, f))

	cancelLoad := b.StartPlacement("m", 7, scheduler.Decision{
		Action: scheduler.ActionLoad,
		Reason: scheduler.ReasonDirectSplit,
		GPUs:   []string{testGPU0, testGPU1},
		Vector: []int64{4000 << 20, 6000 << 20},
	})
	done := waitSwapDone(t, b)
	cancelLoad()

	require.NoError(t, done.Err)
	require.Equal(t, "m", done.ModelID)
	require.Equal(t, uint64(7), done.Generation)

	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1, "one explicit decision must launch exactly one child")
	require.Equal(t, []string{testGPU0 + "," + testGPU1}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))

	argv := fileLines(t, f.argsFile)
	requireArgValue(t, argv, "--gpu-layers", "all")
	requireArgValue(t, argv, "--fit", "off")
	requireArgValue(t, argv, "--split-mode", "layer")
	requireArgValue(t, argv, "--tensor-split", fmt.Sprintf("%d,%d", int64(4000<<20), int64(6000<<20)))
}

func TestRouterPlacement_StartPlacementInvalidPlanDoesNotLaunch(t *testing.T) {
	f := newFakeLlamaServer(t)
	b := newSplitTestRouter(t, newSplitTestProcess(t, f))

	for i, plan := range []scheduler.Decision{
		{
			Action:  scheduler.ActionLoad,
			Reason:  scheduler.ReasonEvictSplit,
			GPUs:    []string{testGPU0, testGPU1},
			Vector:  []int64{1 << 20, 1 << 20},
			Victims: []scheduler.Victim{{Instance: "other"}},
		},
		{
			Action: scheduler.ActionLoad,
			Reason: scheduler.ReasonDirectSplit,
			GPUs:   []string{testGPU1, testGPU0},
			Vector: []int64{1 << 20, 1 << 20},
		},
	} {
		cancelLoad := b.StartPlacement("m", uint64(i+1), plan)
		done := waitSwapDone(t, b)
		cancelLoad()
		require.Error(t, done.Err, "invalid plan %d must be reported as an error", i)
	}

	_, err := os.Stat(f.launchFile)
	require.True(t, os.IsNotExist(err), "an invalid plan must never fall back to an unplaced launch")
}

// splitTestEffects is the minimal Effects+PlacementEffects seam for exercising
// FIFO placement configuration without a router or process machinery.
type splitTestEffects struct{}

func (splitTestEffects) ModelState(string) (process.ProcessState, bool) {
	return process.StateStopped, true
}
func (splitTestEffects) RunningModels() map[string]process.ProcessState { return nil }
func (splitTestEffects) StartSwap(string, uint64, []string) func()      { return func() {} }
func (splitTestEffects) GrantError(scheduler.HandlerReq, error)         {}
func (splitTestEffects) GrantServe(scheduler.HandlerReq, string) bool   { return false }
func (splitTestEffects) StopProcesses(time.Duration, []string)          {}
func (splitTestEffects) StartPlacement(string, uint64, scheduler.Decision) func() {
	return func() {}
}

// EnablePlacement accepts distributed demand: a split-only vector and a single
// demand with a split fallback are both valid placement configurations.
func TestRouterPlacement_EnablePlacementAcceptsSplit(t *testing.T) {
	logs := newPlacementLogs(t)
	for _, tc := range []struct {
		name    string
		request scheduler.Request
	}{
		{
			name:    "single with split fallback",
			request: scheduler.Request{LogicalID: "m", Single: 1 << 30, Split: []int64{1 << 30, 1 << 30}},
		},
		{
			name:    "split only",
			request: scheduler.Request{LogicalID: "m", Split: []int64{1 << 30, 1 << 30}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fifo := scheduler.NewFIFO("test", logs.ProxyLogs, nil, config.FifoConfig{}, nil, splitTestEffects{})
			err := fifo.EnablePlacement(scheduler.PlacementConfig{
				Clock: time.Now,
				GPUs: func() []scheduler.GPU {
					return []scheduler.GPU{{UUID: testGPU0, Rank: 0}, {UUID: testGPU1, Rank: 1}}
				},
				Models: map[string]scheduler.PlacementModel{
					"m": {Request: tc.request},
				},
			})
			require.NoError(t, err)
		})
	}
}
