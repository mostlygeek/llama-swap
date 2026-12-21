package scheduler

import (
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"
)

const placementGiB int64 = 1 << 30

var placementNow = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func placementSignature() ProcessSignature {
	return ProcessSignature{Weights: "model.gguf", Quantization: "q4", Backend: "cuda", Context: 4096}
}

func placementGPUs() []GPU {
	return []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
		{UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
	}
}

func placementVector(gpus []GPU, values map[string]int64) []int64 {
	vector := make([]int64, len(gpus))
	for i, gpu := range gpus {
		vector[i] = values[gpu.UUID]
	}
	return vector
}

func placementAgo(minutes int) time.Time {
	return placementNow.Add(-time.Duration(minutes) * time.Minute)
}

func placementInstance(key, logical string, vector []int64, state InstanceState, active int, protected, committed bool, lastActive time.Time) Instance {
	return Instance{
		Key:        key,
		LogicalID:  logical,
		Signature:  placementSignature(),
		State:      state,
		Vector:     vector,
		Active:     active,
		Protected:  protected,
		Committed:  committed,
		LastActive: lastActive,
	}
}

func placementFresh(percent float64) Utilization {
	return Utilization{Percent: percent, SampledAt: placementNow.Add(-time.Second), Valid: true}
}

func placementStale(percent float64) Utilization {
	return Utilization{Percent: percent, SampledAt: placementNow.Add(-time.Minute), Valid: true}
}

func TestPlacement_ReuseAndWait(t *testing.T) {
	gpus := placementGPUs()
	vector := placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB})

	tests := []struct {
		name       string
		instances  []Instance
		request    Request
		wantAction Action
		wantReason Reason
		wantInst   string
	}{
		{
			name: "ready compatible reuses",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceReady, 0, false, false, placementAgo(5)),
			},
			request:    Request{LogicalID: "logical-a", Signature: placementSignature(), Single: 10 * placementGiB},
			wantAction: ActionReuse,
			wantReason: ReasonCompatibleReady,
			wantInst:   "m",
		},
		{
			name: "loading compatible waits",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceLoading, 0, false, false, placementAgo(5)),
			},
			request:    Request{LogicalID: "logical-a", Signature: placementSignature(), Single: 10 * placementGiB},
			wantAction: ActionWait,
			wantReason: ReasonCompatibleLoading,
			wantInst:   "m",
		},
		{
			name: "saturated compatible waits even with a free GPU",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceSaturated, 2, false, false, placementAgo(5)),
			},
			request:    Request{LogicalID: "logical-a", Signature: placementSignature(), Single: 10 * placementGiB},
			wantAction: ActionWait,
			wantReason: ReasonCompatibleSaturated,
			wantInst:   "m",
		},
		{
			name: "same logical identity with different signature is rejected (D09)",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceReady, 0, false, false, placementAgo(5)),
			},
			request: Request{
				LogicalID: "logical-a",
				Signature: ProcessSignature{Weights: "model.gguf", Quantization: "q8", Backend: "cuda", Context: 4096},
				Single:    10 * placementGiB,
			},
			wantAction: ActionReject,
			wantReason: ReasonContextMismatch,
		},
		{
			name: "committed compatible ready waits instead of reusing",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceReady, 0, false, true, placementAgo(5)),
			},
			request:    Request{LogicalID: "logical-a", Signature: placementSignature(), Single: 10 * placementGiB},
			wantAction: ActionWait,
			wantReason: ReasonCompatibleCommitted,
			wantInst:   "m",
		},
		{
			name: "different logical identity does not reuse",
			instances: []Instance{
				placementInstance("m", "logical-a", vector, InstanceReady, 0, false, false, placementAgo(5)),
			},
			request:    Request{LogicalID: "logical-b", Signature: placementSignature(), Single: 10 * placementGiB},
			wantAction: ActionLoad,
			wantReason: ReasonDirectSingle,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: tc.instances}
			decision := (PhysicalPlanner{}).Plan(placementNow, snapshot, tc.request)
			if decision.Action != tc.wantAction || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s (%s)", decision.Action, decision.Reason, tc.wantAction, tc.wantReason, decision.Detail)
			}
			if decision.Instance != tc.wantInst {
				t.Fatalf("got instance %q, want %q", decision.Instance, tc.wantInst)
			}
		})
	}
}

func TestPlacement_OfflineOnlyFeasibleGPUWaitsForRecovery(t *testing.T) {
	gpus := []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: placementGiB, Offline: true},
		{UUID: "gpu-1", Rank: 1, Capacity: 20 * placementGiB, Margin: placementGiB},
	}
	f := &FIFO{placement: &placementState{cfg: PlacementConfig{GPUStartBlocked: func(string, string) bool { return false }}, planner: PhysicalPlanner{}}}
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: 22 * placementGiB}
	got := f.planReplicasWithUnavailableGPUs("m", placementNow, Snapshot{GPUs: gpus}, request, 1, f.placement.planner)
	if got.Action != ActionWait || got.Reason != ReasonTemporaryCapacity {
		t.Fatalf("decision=%s/%s (%s), want wait for recovery", got.Action, got.Reason, got.Detail)
	}
}

func TestPlacement_StartCircuitRejectsWithUnavailable(t *testing.T) {
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: placementGiB}}
	f := &FIFO{placement: &placementState{cfg: PlacementConfig{GPUStartBlocked: func(_, uuid string) bool { return uuid == "gpu-0" }}, planner: PhysicalPlanner{}}}
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: 8 * placementGiB}
	got := f.planReplicasWithUnavailableGPUs("m", placementNow, Snapshot{GPUs: gpus}, request, 1, f.placement.planner)
	if got.Action != ActionReject || got.Reason != ReasonCircuitOpen {
		t.Fatalf("decision=%s/%s (%s), want circuit rejection", got.Action, got.Reason, got.Detail)
	}
	if (PlacementDecisionError{Reason: got.Reason}).StatusCode() != 503 {
		t.Fatal("open circuit must return HTTP 503")
	}
}

func TestPlacement_DirectSingleAndLoadFallback(t *testing.T) {
	tests := []struct {
		name       string
		gpus       []GPU
		request    Request
		wantGPUs   []string
		wantVec    []int64
		wantReason Reason
	}{
		{
			name:       "both fit with equal fresh utilization picks GPU0",
			gpus:       placementGPUs(),
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-0"},
			wantVec:    []int64{10 * placementGiB, 0},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "only GPU1 fits",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 12 * placementGiB, Margin: 1 * placementGiB}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 18 * placementGiB},
			wantGPUs:   []string{"gpu-1"},
			wantVec:    []int64{0, 18 * placementGiB},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "GPU0 active GPU1 inactive picks GPU1 (T05)",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Active: true}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-1"},
			wantVec:    []int64{0, 10 * placementGiB},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "GPU0 inactive GPU1 active picks GPU0 (T05)",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Active: true}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-0"},
			wantVec:    []int64{10 * placementGiB, 0},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "both inactive fresh utilization picks lower load",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Utilization: placementFresh(70)}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Utilization: placementFresh(10)}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-1"},
			wantVec:    []int64{0, 10 * placementGiB},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "missing samples fall back to activity then rank (T17)",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Active: true}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-1"},
			wantVec:    []int64{0, 10 * placementGiB},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "stale samples do not become zero utilization (T17)",
			gpus:       []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Utilization: placementStale(90)}, {UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Utilization: placementFresh(10)}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB},
			wantGPUs:   []string{"gpu-0"},
			wantVec:    []int64{10 * placementGiB, 0},
			wantReason: ReasonDirectSingle,
		},
		{
			name:       "heterogeneous GPU order and load do not override capacity (T24)",
			gpus:       []GPU{{UUID: "gpu-1", Rank: 1, Capacity: 12 * placementGiB, Margin: 1 * placementGiB, Utilization: placementFresh(0)}, {UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, Utilization: placementFresh(90)}},
			request:    Request{LogicalID: "m", Signature: placementSignature(), Single: 18 * placementGiB},
			wantGPUs:   []string{"gpu-0"},
			wantVec:    []int64{0, 18 * placementGiB},
			wantReason: ReasonDirectSingle,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: tc.gpus}, tc.request)
			if decision.Action != ActionLoad || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, tc.wantReason, decision.Detail)
			}
			if !reflect.DeepEqual(decision.GPUs, tc.wantGPUs) {
				t.Fatalf("got GPUs %v, want %v", decision.GPUs, tc.wantGPUs)
			}
			if !reflect.DeepEqual(decision.Vector, tc.wantVec) {
				t.Fatalf("got vector %v, want %v", decision.Vector, tc.wantVec)
			}
		})
	}
}

func TestPlacement_ActiveDerivedFromInstances(t *testing.T) {
	gpus := placementGPUs()
	const requestBytes = 10 * placementGiB
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: requestBytes}

	tests := []struct {
		name       string
		instances  []Instance
		wantGPU    string
		wantVector []int64
	}{
		{
			name: "active request on GPU0 counts as active even when GPU.Active is false",
			instances: []Instance{
				placementInstance("busy0", "other-0", placementVector(gpus, map[string]int64{"gpu-0": 5 * placementGiB}), InstanceReady, 1, false, false, placementAgo(1)),
			},
			wantGPU:    "gpu-1",
			wantVector: []int64{0, requestBytes},
		},
		{
			name: "active request on GPU1 counts as active even when GPU.Active is false",
			instances: []Instance{
				placementInstance("busy1", "other-1", placementVector(gpus, map[string]int64{"gpu-1": 5 * placementGiB}), InstanceReady, 1, false, false, placementAgo(1)),
			},
			wantGPU:    "gpu-0",
			wantVector: []int64{requestBytes, 0},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: tc.instances}, request)
			if decision.Action != ActionLoad || decision.Reason != ReasonDirectSingle {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, ReasonDirectSingle, decision.Detail)
			}
			if !reflect.DeepEqual(decision.GPUs, []string{tc.wantGPU}) {
				t.Fatalf("got GPUs %v, want [%s]", decision.GPUs, tc.wantGPU)
			}
			if !reflect.DeepEqual(decision.Vector, tc.wantVector) {
				t.Fatalf("got vector %v, want %v", decision.Vector, tc.wantVector)
			}
		})
	}
}

func TestPlacement_EvictSingle(t *testing.T) {
	gpus := placementGPUs()

	tests := []struct {
		name        string
		instances   []Instance
		request     Request
		wantGPUs    []string
		wantVec     []int64
		wantVictims []string
	}{
		{
			name: "only GPU0 has sufficient victims",
			instances: []Instance{
				placementInstance("v0", "old", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
				placementInstance("busy1", "busy", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-0"},
			wantVec:     []int64{20 * placementGiB, 0},
			wantVictims: []string{"v0"},
		},
		{
			name: "only GPU1 has sufficient victims",
			instances: []Instance{
				placementInstance("busy0", "busy", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
				placementInstance("v1", "old", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-1"},
			wantVec:     []int64{0, 20 * placementGiB},
			wantVictims: []string{"v1"},
		},
		{
			name: "LRU favors GPU1 older victim",
			instances: []Instance{
				placementInstance("v0", "old0", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(10)),
				placementInstance("v1", "old1", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(40)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-1"},
			wantVec:     []int64{0, 20 * placementGiB},
			wantVictims: []string{"v1"},
		},
		{
			name: "LRU tie falls back to configured GPU0",
			instances: []Instance{
				placementInstance("v0", "old0", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
				placementInstance("v1", "old1", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-0"},
			wantVec:     []int64{20 * placementGiB, 0},
			wantVictims: []string{"v0"},
		},
		{
			name: "max-min age prefers intermediate victim over old plus recent (case 25)",
			instances: []Instance{
				placementInstance("old", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(60)),
				placementInstance("recent", "recent-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(5)),
				placementInstance("mid", "mid-b", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-1"},
			wantVec:     []int64{0, 20 * placementGiB},
			wantVictims: []string{"mid"},
		},
		{
			name: "multiple old victims beat one recent victim (T06)",
			instances: []Instance{
				placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(60)),
				placementInstance("b", "old-b", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
				placementInstance("c", "old-c", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(15)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-0"},
			wantVec:     []int64{20 * placementGiB, 0},
			wantVictims: []string{"a", "b"},
		},
		{
			name: "distributed victim is evicted whole and listed once (T15)",
			instances: []Instance{
				placementInstance("dual", "old-dual", placementVector(gpus, map[string]int64{"gpu-0": 12 * placementGiB, "gpu-1": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-0"},
			wantVec:     []int64{20 * placementGiB, 0},
			wantVictims: []string{"dual"},
		},
		{
			name: "redundant oldest victim is pruned when the newer one alone covers the deficit",
			instances: []Instance{
				placementInstance("active0", "busy", placementVector(gpus, map[string]int64{"gpu-0": 2 * placementGiB}), InstanceReady, 1, false, false, placementAgo(1)),
				placementInstance("oldest", "old-1", placementVector(gpus, map[string]int64{"gpu-0": 1 * placementGiB}), InstanceReady, 0, false, false, placementAgo(60)),
				placementInstance("newer", "old-10", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
				placementInstance("blocker", "protected-1", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, true, false, placementAgo(20)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantGPUs:    []string{"gpu-0"},
			wantVec:     []int64{20 * placementGiB, 0},
			wantVictims: []string{"newer"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: tc.instances}, tc.request)
			if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, ReasonEvictSingle, decision.Detail)
			}
			if !reflect.DeepEqual(decision.GPUs, tc.wantGPUs) {
				t.Fatalf("got GPUs %v, want %v", decision.GPUs, tc.wantGPUs)
			}
			if !reflect.DeepEqual(decision.Vector, tc.wantVec) {
				t.Fatalf("got vector %v, want %v", decision.Vector, tc.wantVec)
			}
			var victims []string
			for _, victim := range decision.Victims {
				victims = append(victims, victim.Instance)
			}
			if !reflect.DeepEqual(victims, tc.wantVictims) {
				t.Fatalf("got victims %v, want %v", victims, tc.wantVictims)
			}
		})
	}
}

func TestPlacement_T07_IneligibleVictims(t *testing.T) {
	gpus := placementGPUs()

	tests := []struct {
		name       string
		oldest     Instance
		wantGPU    string
		wantVictim string
	}{
		{
			name:    "active victim excluded",
			oldest:  placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 1, false, false, placementAgo(60)),
			wantGPU: "gpu-1", wantVictim: "c",
		},
		{
			name:    "protected victim excluded",
			oldest:  placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, true, false, placementAgo(60)),
			wantGPU: "gpu-1", wantVictim: "c",
		},
		{
			name:    "committed victim excluded",
			oldest:  placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, true, placementAgo(60)),
			wantGPU: "gpu-1", wantVictim: "c",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			instances := []Instance{
				tc.oldest,
				placementInstance("b", "old-b", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
				placementInstance("c", "old-c", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(15)),
			}
			request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB}
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
			if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, ReasonEvictSingle, decision.Detail)
			}
			if len(decision.GPUs) != 1 || decision.GPUs[0] != tc.wantGPU {
				t.Fatalf("got GPUs %v, want [%s]", decision.GPUs, tc.wantGPU)
			}
			if len(decision.Victims) != 1 || decision.Victims[0].Instance != tc.wantVictim {
				t.Fatalf("got victims %+v, want [%s]", decision.Victims, tc.wantVictim)
			}
		})
	}
}

func TestPlacement_T08_InsufficientVictims(t *testing.T) {
	gpus := placementGPUs()
	instances := []Instance{
		placementInstance("busy", "busy", placementVector(gpus, map[string]int64{"gpu-0": 15 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
		placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 3 * placementGiB}), InstanceReady, 0, false, false, placementAgo(90)),
		placementInstance("b", "old-b", placementVector(gpus, map[string]int64{"gpu-0": 2 * placementGiB}), InstanceReady, 0, false, false, placementAgo(80)),
		placementInstance("c", "old-c", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(15)),
	}
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB}
	decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
	if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle {
		t.Fatalf("got %s/%s, want load/%s", decision.Action, decision.Reason, ReasonEvictSingle)
	}
	if !reflect.DeepEqual(decision.GPUs, []string{"gpu-1"}) {
		t.Fatalf("got GPUs %v, want [gpu-1]", decision.GPUs)
	}
	if len(decision.Victims) != 1 || decision.Victims[0].Instance != "c" {
		t.Fatalf("got victims %+v, want [c]", decision.Victims)
	}
}

func TestPlacement_D02_StrictSingleEvictionOverSplit(t *testing.T) {
	gpus := placementGPUs()

	tests := []struct {
		name       string
		split      []int64
		wantReason Reason
	}{
		{
			name:       "single eviction beats direct split (case 16/27)",
			split:      []int64{10 * placementGiB, 10 * placementGiB},
			wantReason: ReasonEvictSingle,
		},
		{
			name:       "single eviction beats dual eviction (case 30)",
			split:      []int64{20 * placementGiB, 20 * placementGiB},
			wantReason: ReasonEvictSingle,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			instances := []Instance{
				placementInstance("v0", "old0", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
				placementInstance("v1", "old1", placementVector(gpus, map[string]int64{"gpu-1": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(10)),
			}
			request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB, Split: tc.split}
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
			if decision.Action != ActionLoad || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, tc.wantReason, decision.Detail)
			}
			if !reflect.DeepEqual(decision.GPUs, []string{"gpu-0"}) {
				t.Fatalf("got GPUs %v, want [gpu-0]", decision.GPUs)
			}
			if len(decision.Victims) != 1 || decision.Victims[0].Instance != "v0" {
				t.Fatalf("got victims %+v, want [v0]", decision.Victims)
			}
			if !reflect.DeepEqual(decision.Vector, []int64{20 * placementGiB, 0}) {
				t.Fatalf("got vector %v, want single-GPU vector", decision.Vector)
			}
		})
	}
}

func TestPlacement_Dual(t *testing.T) {
	gpus := placementGPUs()

	tests := []struct {
		name        string
		instances   []Instance
		request     Request
		wantReason  Reason
		wantGPUs    []string
		wantVec     []int64
		wantVictims []string
	}{
		{
			name:       "direct split needs no victims",
			request:    Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{12 * placementGiB, 12 * placementGiB}},
			wantReason: ReasonDirectSplit,
			wantGPUs:   []string{"gpu-0", "gpu-1"},
			wantVec:    []int64{12 * placementGiB, 12 * placementGiB},
		},
		{
			name: "split evicts one complete victim per deficit GPU (T16)",
			instances: []Instance{
				placementInstance("v0", "old0", placementVector(gpus, map[string]int64{"gpu-0": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
				placementInstance("v1", "old1", placementVector(gpus, map[string]int64{"gpu-1": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(10)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{20 * placementGiB, 20 * placementGiB}},
			wantReason:  ReasonEvictSplit,
			wantGPUs:    []string{"gpu-0", "gpu-1"},
			wantVec:     []int64{20 * placementGiB, 20 * placementGiB},
			wantVictims: []string{"v0", "v1"},
		},
		{
			name: "asymmetric split evicts only the deficit GPU",
			instances: []Instance{
				placementInstance("v0", "old0", placementVector(gpus, map[string]int64{"gpu-0": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{20 * placementGiB, 10 * placementGiB}},
			wantReason:  ReasonEvictSplit,
			wantGPUs:    []string{"gpu-0", "gpu-1"},
			wantVec:     []int64{20 * placementGiB, 10 * placementGiB},
			wantVictims: []string{"v0"},
		},
		{
			name: "split never evicts a resident on a non-deficit GPU or an unnecessary old victim",
			instances: []Instance{
				placementInstance("a", "old-a", placementVector(gpus, map[string]int64{"gpu-0": 5 * placementGiB}), InstanceReady, 0, false, false, placementAgo(60)),
				placementInstance("b", "old-b", placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(50)),
				placementInstance("c", "old-c", placementVector(gpus, map[string]int64{"gpu-1": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(70)),
			},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{17 * placementGiB, 10 * placementGiB}},
			wantReason:  ReasonEvictSplit,
			wantGPUs:    []string{"gpu-0", "gpu-1"},
			wantVec:     []int64{17 * placementGiB, 10 * placementGiB},
			wantVictims: []string{"b"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: tc.instances}, tc.request)
			if decision.Action != ActionLoad || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, tc.wantReason, decision.Detail)
			}
			if !reflect.DeepEqual(decision.GPUs, tc.wantGPUs) {
				t.Fatalf("got GPUs %v, want %v", decision.GPUs, tc.wantGPUs)
			}
			if !reflect.DeepEqual(decision.Vector, tc.wantVec) {
				t.Fatalf("got vector %v, want %v", decision.Vector, tc.wantVec)
			}
			var victims []string
			for _, victim := range decision.Victims {
				victims = append(victims, victim.Instance)
			}
			if !reflect.DeepEqual(victims, tc.wantVictims) {
				t.Fatalf("got victims %v, want %v", victims, tc.wantVictims)
			}
		})
	}
}

func TestPlacement_LoadEvictionDeficit(t *testing.T) {
	gpus := placementGPUs()

	t.Run("case 26 reports only the target deficit before freeing", func(t *testing.T) {
		instances := []Instance{
			placementInstance("dual", "old-dual", placementVector(gpus, map[string]int64{"gpu-0": 12 * placementGiB, "gpu-1": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
			placementInstance("blocker", "protected-1", placementVector(gpus, map[string]int64{"gpu-1": 5 * placementGiB}), InstanceReady, 0, true, false, placementAgo(5)),
		}
		request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB}
		decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
		if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle {
			t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, ReasonEvictSingle, decision.Detail)
		}
		if !reflect.DeepEqual(decision.GPUs, []string{"gpu-0"}) {
			t.Fatalf("got GPUs %v, want [gpu-0]", decision.GPUs)
		}
		if !reflect.DeepEqual(decision.Vector, []int64{20 * placementGiB, 0}) {
			t.Fatalf("got vector %v, want [20GiB 0]", decision.Vector)
		}
		wantDeficit := []Deficit{{GPU: "gpu-0", Bytes: 9 * placementGiB}}
		if !reflect.DeepEqual(decision.Deficit, wantDeficit) {
			t.Fatalf("got deficit %+v, want %+v", decision.Deficit, wantDeficit)
		}
		var victims []string
		for _, victim := range decision.Victims {
			victims = append(victims, victim.Instance)
		}
		if !reflect.DeepEqual(victims, []string{"dual"}) {
			t.Fatalf("got victims %v, want [dual]", victims)
		}
	})

	t.Run("split eviction reports only GPUs short before freeing", func(t *testing.T) {
		instances := []Instance{
			placementInstance("v0", "old-0", placementVector(gpus, map[string]int64{"gpu-0": 12 * placementGiB}), InstanceReady, 0, false, false, placementAgo(20)),
		}
		request := Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{20 * placementGiB, 10 * placementGiB}}
		decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
		if decision.Action != ActionLoad || decision.Reason != ReasonEvictSplit {
			t.Fatalf("got %s/%s, want load/%s (%s)", decision.Action, decision.Reason, ReasonEvictSplit, decision.Detail)
		}
		wantDeficit := []Deficit{{GPU: "gpu-0", Bytes: 9 * placementGiB}}
		if !reflect.DeepEqual(decision.Deficit, wantDeficit) {
			t.Fatalf("got deficit %+v, want %+v", decision.Deficit, wantDeficit)
		}
		if !reflect.DeepEqual(decision.Vector, request.Split) {
			t.Fatalf("got vector %v, want %v", decision.Vector, request.Split)
		}
	})
}

func TestPlacement_TemporaryVersusImpossible(t *testing.T) {
	gpus := placementGPUs()

	tests := []struct {
		name        string
		snapshot    Snapshot
		request     Request
		wantAction  Action
		wantReason  Reason
		wantDeficit map[string]int64
	}{
		{
			name: "active residents make capacity temporary",
			snapshot: Snapshot{GPUs: gpus, Instances: []Instance{
				placementInstance("a0", "active0", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
				placementInstance("a1", "active1", placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
			}},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantAction:  ActionWait,
			wantReason:  ReasonTemporaryCapacity,
			wantDeficit: map[string]int64{"gpu-0": 17 * placementGiB, "gpu-1": 17 * placementGiB},
		},
		{
			name: "external memory is temporary pressure (case 33/T18)",
			snapshot: Snapshot{GPUs: []GPU{
				{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, External: 20 * placementGiB},
				{UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB, External: 20 * placementGiB},
			}},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantAction:  ActionWait,
			wantReason:  ReasonExternalPressure,
			wantDeficit: map[string]int64{"gpu-0": 17 * placementGiB, "gpu-1": 17 * placementGiB},
		},
		{
			name: "pending reservations are temporary pressure",
			snapshot: Snapshot{GPUs: gpus, Reservations: []Reservation{
				{Key: "r0", Vector: placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB})},
				{Key: "r1", Vector: placementVector(gpus, map[string]int64{"gpu-1": 20 * placementGiB})},
			}},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB},
			wantAction:  ActionWait,
			wantReason:  ReasonReservationPressure,
			wantDeficit: map[string]int64{"gpu-0": 17 * placementGiB, "gpu-1": 17 * placementGiB},
		},
		{
			name:        "request larger than any empty GPU is impossible",
			snapshot:    Snapshot{GPUs: gpus},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Single: 30 * placementGiB},
			wantAction:  ActionReject,
			wantReason:  ReasonImpossible,
			wantDeficit: map[string]int64{"gpu-0": 7 * placementGiB, "gpu-1": 7 * placementGiB},
		},
		{
			name: "split part larger than a GPU is impossible",
			snapshot: Snapshot{GPUs: []GPU{
				{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
				{UUID: "gpu-1", Rank: 1, Capacity: 12 * placementGiB, Margin: 1 * placementGiB},
			}},
			request:     Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{20 * placementGiB, 20 * placementGiB}},
			wantAction:  ActionReject,
			wantReason:  ReasonImpossible,
			wantDeficit: map[string]int64{"gpu-1": 9 * placementGiB},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, tc.snapshot, tc.request)
			if decision.Action != tc.wantAction || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s (%s)", decision.Action, decision.Reason, tc.wantAction, tc.wantReason, decision.Detail)
			}
			gotDeficit := map[string]int64{}
			for _, deficit := range decision.Deficit {
				gotDeficit[deficit.GPU] = deficit.Bytes
			}
			if !reflect.DeepEqual(gotDeficit, tc.wantDeficit) {
				t.Fatalf("got deficit %v, want %v", gotDeficit, tc.wantDeficit)
			}
		})
	}
}

func TestPlacement_ResidentAndReservedCountedOnce(t *testing.T) {
	gpus := placementGPUs()
	tenGiB := placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB})

	tests := []struct {
		name       string
		snapshot   Snapshot
		request    Request
		wantAction Action
		wantReason Reason
	}{
		{
			name: "reservation sharing a resident key is not counted twice",
			snapshot: Snapshot{GPUs: gpus,
				Instances:    []Instance{placementInstance("m", "other", tenGiB, InstanceReady, 1, false, false, placementAgo(5))},
				Reservations: []Reservation{{Key: "m", Vector: tenGiB}},
			},
			request:    Request{LogicalID: "new", Signature: placementSignature(), Single: 13 * placementGiB},
			wantAction: ActionLoad,
			wantReason: ReasonDirectSingle,
		},
		{
			name: "duplicate reservation keys are counted once",
			snapshot: Snapshot{GPUs: gpus,
				Reservations: []Reservation{{Key: "r", Vector: tenGiB}, {Key: "r", Vector: tenGiB}},
			},
			request:    Request{LogicalID: "new", Signature: placementSignature(), Single: 13 * placementGiB},
			wantAction: ActionLoad,
			wantReason: ReasonDirectSingle,
		},
		{
			name: "distinct reservation keys are both counted",
			snapshot: Snapshot{GPUs: gpus,
				Reservations: []Reservation{
					{Key: "r1", Vector: placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB})},
					{Key: "r2", Vector: placementVector(gpus, map[string]int64{"gpu-1": 10 * placementGiB})},
				},
			},
			request:    Request{LogicalID: "new", Signature: placementSignature(), Single: 14 * placementGiB},
			wantAction: ActionWait,
			wantReason: ReasonReservationPressure,
		},
		{
			name: "reservation sharing a protected resident key is not counted twice",
			snapshot: Snapshot{GPUs: gpus,
				Instances:    []Instance{placementInstance("p", "protected", tenGiB, InstanceReady, 0, true, false, placementAgo(5))},
				Reservations: []Reservation{{Key: "p", Vector: tenGiB}},
			},
			request:    Request{LogicalID: "new", Signature: placementSignature(), Single: 13 * placementGiB},
			wantAction: ActionLoad,
			wantReason: ReasonDirectSingle,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, tc.snapshot, tc.request)
			if decision.Action != tc.wantAction || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s (%s)", decision.Action, decision.Reason, tc.wantAction, tc.wantReason, decision.Detail)
			}
		})
	}
}

func TestPlacement_NegativeAvailabilityBlocksNewAdmissions(t *testing.T) {
	gpus := placementGPUs()

	t.Run("healthy ready instance is reused despite unrelated GPU overcommit", func(t *testing.T) {
		overloaded := placementGPUs()
		overloaded[0].External = 20 * placementGiB
		instances := []Instance{
			placementInstance("resident", "busy", placementVector(overloaded, map[string]int64{"gpu-0": 5 * placementGiB}), InstanceReady, 1, false, false, placementAgo(5)),
			placementInstance("ready", "logical-a", placementVector(overloaded, map[string]int64{"gpu-1": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(5)),
		}
		request := Request{LogicalID: "logical-a", Signature: placementSignature(), Single: 10 * placementGiB}
		decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: overloaded, Instances: instances}, request)
		if decision.Action != ActionReuse || decision.Instance != "ready" {
			t.Fatalf("got %s/%s for %q, want reuse/ready", decision.Action, decision.Reason, decision.Instance)
		}
	})

	t.Run("reservation overcommit blocks a load that fits on the other GPU", func(t *testing.T) {
		snapshot := Snapshot{
			GPUs: gpus,
			Reservations: []Reservation{
				{Key: "r0", Vector: placementVector(gpus, map[string]int64{"gpu-0": 30 * placementGiB})},
			},
		}
		request := Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB}
		decision := (PhysicalPlanner{}).Plan(placementNow, snapshot, request)
		if decision.Action != ActionWait || decision.Reason != ReasonReservationPressure {
			t.Fatalf("got %s/%s, want wait/%s (%s)", decision.Action, decision.Reason, ReasonReservationPressure, decision.Detail)
		}
		if decision.Reason == ReasonDirectSingle || decision.Reason == ReasonEvictSingle {
			t.Fatalf("unexpected admission: %+v", decision)
		}
	})

	t.Run("protected resident overcommit blocks eviction and load on the other GPU", func(t *testing.T) {
		instances := []Instance{
			placementInstance("protected", "protected-0", placementVector(gpus, map[string]int64{"gpu-0": 30 * placementGiB}), InstanceReady, 0, true, false, placementAgo(5)),
			placementInstance("idle", "idle-1", placementVector(gpus, map[string]int64{"gpu-1": 10 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
		}
		request := Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB}
		decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
		if decision.Action != ActionWait || decision.Reason != ReasonTemporaryCapacity {
			t.Fatalf("got %s/%s, want wait/%s (%s)", decision.Action, decision.Reason, ReasonTemporaryCapacity, decision.Detail)
		}
		if len(decision.Victims) != 0 {
			t.Fatalf("got victims %+v, want none", decision.Victims)
		}
	})
}

func TestPlacement_FutureFeasibleSaturates(t *testing.T) {
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: placementGiB}}
	snapshot := Snapshot{
		GPUs: gpus,
		Instances: []Instance{
			placementInstance("p0", "protected-0", []int64{math.MaxInt64}, InstanceReady, 0, true, false, placementAgo(5)),
			placementInstance("p1", "protected-1", []int64{math.MaxInt64}, InstanceReady, 0, true, false, placementAgo(5)),
		},
		Reservations: []Reservation{
			{Key: "r", Vector: []int64{math.MaxInt64}},
		},
	}
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB}
	if futureFeasible(snapshot, request, false, false) {
		t.Fatal("expected futureFeasible to be false when protected usage saturates")
	}
	if futureFeasible(snapshot, request, true, true) {
		t.Fatal("expected futureFeasible to be false when protected and reserved usage saturate")
	}
	decision := (PhysicalPlanner{}).Plan(placementNow, snapshot, request)
	if decision.Action != ActionReject || decision.Reason != ReasonImpossible {
		t.Fatalf("got %s/%s, want reject/%s (%s)", decision.Action, decision.Reason, ReasonImpossible, decision.Detail)
	}
}

func TestPlacement_ReadyReuseIgnoresExternalOvercommitButRequiresHealthyGPU(t *testing.T) {
	for _, maxReplicas := range []int{1, 2} {
		t.Run(fmt.Sprintf("max replicas %d", maxReplicas), func(t *testing.T) {
			gpu := GPU{UUID: "gpu-0", Rank: 0, Capacity: 10 * placementGiB, Margin: placementGiB, External: 12 * placementGiB}
			instance := placementInstance("m", "m", []int64{8 * placementGiB}, InstanceReady, 0, false, false, placementNow)
			request := Request{LogicalID: "m", Signature: placementSignature(), Single: 8 * placementGiB}
			planner := PhysicalPlanner{}

			got := planner.PlanReplicas(placementNow, Snapshot{GPUs: []GPU{gpu}, Instances: []Instance{instance}}, request, maxReplicas)
			if got.Action != ActionReuse || got.Instance != "m" {
				t.Fatalf("healthy ready instance plan = %s/%s %q, want reuse/m", got.Action, got.Reason, got.Instance)
			}

			gpu.Suspect = true
			got = planner.PlanReplicas(placementNow, Snapshot{GPUs: []GPU{gpu}, Instances: []Instance{instance}}, request, maxReplicas)
			if got.Action == ActionReuse {
				t.Fatalf("suspect GPU instance was reused: %+v", got)
			}
		})
	}
}

func TestPlacement_InvalidInputs(t *testing.T) {
	validGPUs := placementGPUs()
	validRequest := Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB}
	validVector := placementVector(validGPUs, map[string]int64{"gpu-0": 10 * placementGiB})

	tests := []struct {
		name     string
		snapshot Snapshot
		request  Request
	}{
		{name: "no GPUs", snapshot: Snapshot{}, request: validRequest},
		{name: "duplicate UUID", snapshot: Snapshot{GPUs: []GPU{{UUID: "g", Rank: 0, Capacity: 10 * placementGiB}, {UUID: "g", Rank: 1, Capacity: 10 * placementGiB}}}, request: validRequest},
		{name: "duplicate rank", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB}, {UUID: "b", Rank: 0, Capacity: 10 * placementGiB}}}, request: validRequest},
		{name: "non-positive capacity", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 0}}}, request: validRequest},
		{name: "margin exceeds capacity", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB, Margin: 11 * placementGiB}}}, request: validRequest},
		{name: "utilization above 100", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB, Utilization: Utilization{Percent: 100.1, Valid: true}}}}, request: validRequest},
		{name: "utilization below zero", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB, Utilization: Utilization{Percent: -1, Valid: true}}}}, request: validRequest},
		{name: "utilization NaN", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB, Utilization: Utilization{Percent: math.NaN(), Valid: true}}}}, request: validRequest},
		{name: "utilization infinity", snapshot: Snapshot{GPUs: []GPU{{UUID: "a", Rank: 0, Capacity: 10 * placementGiB, Utilization: Utilization{Percent: math.Inf(1), Valid: true}}}}, request: validRequest},
		{name: "instance vector length mismatch", snapshot: Snapshot{GPUs: validGPUs, Instances: []Instance{{Key: "i", LogicalID: "x", State: InstanceReady, Vector: []int64{1}}}}, request: validRequest},
		{name: "negative instance vector", snapshot: Snapshot{GPUs: validGPUs, Instances: []Instance{{Key: "i", LogicalID: "x", State: InstanceReady, Vector: []int64{-1, 0}}}}, request: validRequest},
		{name: "unknown instance state", snapshot: Snapshot{GPUs: validGPUs, Instances: []Instance{{Key: "i", LogicalID: "x", State: "unknown", Vector: validVector}}}, request: validRequest},
		{name: "duplicate instance key", snapshot: Snapshot{GPUs: validGPUs, Instances: []Instance{{Key: "i", LogicalID: "x", State: InstanceReady, Vector: validVector}, {Key: "i", LogicalID: "y", State: InstanceReady, Vector: validVector}}}, request: validRequest},
		{name: "reservation vector length mismatch", snapshot: Snapshot{GPUs: validGPUs, Reservations: []Reservation{{Key: "r", Vector: []int64{1}}}}, request: validRequest},
		{name: "negative reservation vector", snapshot: Snapshot{GPUs: validGPUs, Reservations: []Reservation{{Key: "r", Vector: []int64{-1, 0}}}}, request: validRequest},
		{name: "duplicate reservation key with conflicting vectors", snapshot: Snapshot{GPUs: validGPUs, Reservations: []Reservation{
			{Key: "r", Vector: placementVector(validGPUs, map[string]int64{"gpu-0": 10 * placementGiB})},
			{Key: "r", Vector: placementVector(validGPUs, map[string]int64{"gpu-1": 10 * placementGiB})},
		}}, request: validRequest},
		{name: "reservation vector conflicts with resident key", snapshot: Snapshot{GPUs: validGPUs,
			Instances:    []Instance{placementInstance("i", "x", validVector, InstanceReady, 0, false, false, placementAgo(5))},
			Reservations: []Reservation{{Key: "i", Vector: placementVector(validGPUs, map[string]int64{"gpu-0": 5 * placementGiB})}},
		}, request: validRequest},
		{name: "empty logical identity", snapshot: Snapshot{GPUs: validGPUs}, request: Request{Signature: placementSignature(), Single: placementGiB}},
		{name: "negative single demand", snapshot: Snapshot{GPUs: validGPUs}, request: Request{LogicalID: "m", Signature: placementSignature(), Single: -1}},
		{name: "split vector length mismatch", snapshot: Snapshot{GPUs: validGPUs}, request: Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{placementGiB}}},
		{name: "split vector with one GPU", snapshot: Snapshot{GPUs: validGPUs}, request: Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{placementGiB, 0}}},
		{name: "split vector with negative entry", snapshot: Snapshot{GPUs: validGPUs}, request: Request{LogicalID: "m", Signature: placementSignature(), Split: []int64{placementGiB, -1}}},
		{name: "no memory demand", snapshot: Snapshot{GPUs: validGPUs}, request: Request{LogicalID: "m", Signature: placementSignature()}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, tc.snapshot, tc.request)
			if decision.Action != ActionReject || decision.Reason != ReasonInvalidInput {
				t.Fatalf("got %s/%s, want reject/%s", decision.Action, decision.Reason, ReasonInvalidInput)
			}
			if decision.Detail == "" {
				t.Fatal("expected an invalid-input detail")
			}
		})
	}
}

func TestPlacement_OvercommitDoesNotOverflow(t *testing.T) {
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB}}

	tests := []struct {
		name          string
		used          int64
		requestSingle int64
		wantAction    Action
		wantReason    Reason
		wantDeficit   int64
	}{
		{
			name:          "protected resident overcommits and cannot be evicted",
			used:          30 * placementGiB,
			requestSingle: 20 * placementGiB,
			wantAction:    ActionReject,
			wantReason:    ReasonImpossible,
			wantDeficit:   27 * placementGiB,
		},
		{
			name:          "max int64 resident clamps instead of overflowing",
			used:          math.MaxInt64,
			requestSingle: math.MaxInt64,
			wantAction:    ActionReject,
			wantReason:    ReasonImpossible,
			wantDeficit:   math.MaxInt64,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
				placementInstance("p", "protected", []int64{tc.used}, InstanceReady, 0, true, false, placementAgo(5)),
			}}
			request := Request{LogicalID: "m", Signature: placementSignature(), Single: tc.requestSingle}
			decision := (PhysicalPlanner{}).Plan(placementNow, snapshot, request)
			if decision.Action != tc.wantAction || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s", decision.Action, decision.Reason, tc.wantAction, tc.wantReason)
			}
			if len(decision.Deficit) != 1 || decision.Deficit[0].Bytes != tc.wantDeficit {
				t.Fatalf("got deficit %+v, want %d", decision.Deficit, tc.wantDeficit)
			}
		})
	}
}

func TestPlacement_OverflowedUsageIsNotHiddenByClamp(t *testing.T) {
	gpus := []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: math.MaxInt64},
		{UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
	}
	request := Request{LogicalID: "new", Signature: placementSignature(), Single: 1}
	overflowing := placementInstance("big", "busy-big", []int64{math.MaxInt64, 0}, InstanceReady, 0, false, false, placementAgo(30))

	tests := []struct {
		name       string
		snapshot   Snapshot
		wantReason Reason
	}{
		{
			name: "two residents sum past capacity",
			snapshot: Snapshot{GPUs: gpus, Instances: []Instance{
				overflowing,
				placementInstance("small", "busy-small", []int64{1, 0}, InstanceReady, 0, false, false, placementAgo(20)),
			}},
			wantReason: ReasonTemporaryCapacity,
		},
		{
			name: "resident plus reservation sum past capacity",
			snapshot: Snapshot{GPUs: gpus,
				Instances:    []Instance{overflowing},
				Reservations: []Reservation{{Key: "pending", Vector: []int64{1, 0}}},
			},
			wantReason: ReasonReservationPressure,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			decision := (PhysicalPlanner{}).Plan(placementNow, tc.snapshot, request)
			if decision.Action != ActionWait || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want wait/%s (%s)", decision.Action, decision.Reason, tc.wantReason, decision.Detail)
			}
			if len(decision.GPUs) != 0 || len(decision.Victims) != 0 {
				t.Fatalf("unexpected admission: %+v", decision)
			}
			wantDeficit := []Deficit{{GPU: "gpu-0", Bytes: 2}}
			if !reflect.DeepEqual(decision.Deficit, wantDeficit) {
				t.Fatalf("got deficit %+v, want %+v", decision.Deficit, wantDeficit)
			}
		})
	}
}

func TestPlacement_DoesNotMutateSnapshot(t *testing.T) {
	gpus := placementGPUs()
	snapshot := Snapshot{
		GPUs: gpus,
		Instances: []Instance{
			placementInstance("v", "old", placementVector(gpus, map[string]int64{"gpu-0": 20 * placementGiB}), InstanceReady, 0, false, false, placementAgo(30)),
		},
		Reservations: []Reservation{
			{Key: "r", Vector: placementVector(gpus, map[string]int64{"gpu-1": 2 * placementGiB})},
		},
	}
	before := clonePlacementSnapshot(snapshot)
	request := Request{LogicalID: "m", Signature: placementSignature(), Single: 20 * placementGiB}
	_ = (PhysicalPlanner{}).Plan(placementNow, snapshot, request)
	if !reflect.DeepEqual(snapshot, before) {
		t.Fatalf("snapshot mutated: got %+v, want %+v", snapshot, before)
	}
}

func clonePlacementSnapshot(snapshot Snapshot) Snapshot {
	out := Snapshot{GPUs: append([]GPU(nil), snapshot.GPUs...)}
	for _, inst := range snapshot.Instances {
		inst.Vector = append([]int64(nil), inst.Vector...)
		out.Instances = append(out.Instances, inst)
	}
	for _, reservation := range snapshot.Reservations {
		reservation.Vector = append([]int64(nil), reservation.Vector...)
		out.Reservations = append(out.Reservations, reservation)
	}
	return out
}

func TestPlacement_ContextIsPartOfResidency(t *testing.T) {
	gpus := placementGPUs()
	vector := placementVector(gpus, map[string]int64{"gpu-0": 10 * placementGiB})
	instances := []Instance{
		placementInstance("m", "logical-a", vector, InstanceReady, 0, false, false, placementAgo(5)),
	}

	tests := []struct {
		name       string
		context    int
		wantAction Action
		wantReason Reason
	}{
		{name: "same context reuses", context: placementSignature().Context, wantAction: ActionReuse, wantReason: ReasonCompatibleReady},
		{name: "different context is rejected", context: placementSignature().Context * 2, wantAction: ActionReject, wantReason: ReasonContextMismatch},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			signature := placementSignature()
			signature.Context = tc.context
			request := Request{LogicalID: "logical-a", Signature: signature, Single: 10 * placementGiB}
			decision := (PhysicalPlanner{}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
			if decision.Action != tc.wantAction || decision.Reason != tc.wantReason {
				t.Fatalf("got %s/%s, want %s/%s (%s)", decision.Action, decision.Reason, tc.wantAction, tc.wantReason, decision.Detail)
			}
		})
	}
}

func TestPlacement_DemandPolicyChoosesLowerDemandGPUAndKeepsLRUTies(t *testing.T) {
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 10 * placementGiB}, {UUID: "gpu-1", Rank: 1, Capacity: 10 * placementGiB}}
	instances := []Instance{
		{Key: "frequent", LogicalID: "frequent", Signature: placementSignature(), State: InstanceReady, Vector: []int64{8 * placementGiB, 0}, Demand: 10, LastActive: placementAgo(10)},
		{Key: "rare", LogicalID: "rare", Signature: placementSignature(), State: InstanceReady, Vector: []int64{0, 8 * placementGiB}, Demand: 1, LastActive: placementAgo(1)},
	}
	snapshot := Snapshot{GPUs: gpus, Instances: instances}
	request := Request{LogicalID: "target", Signature: placementSignature(), Single: 9 * placementGiB}

	lru := (PhysicalPlanner{}).Plan(placementNow, snapshot, request)
	if lru.Action != ActionLoad || lru.GPUs[0] != "gpu-0" {
		t.Fatalf("default LRU decision=%+v, want eviction on older gpu-0", lru)
	}
	demand := (PhysicalPlanner{EvictionPolicy: "demand"}).Plan(placementNow, snapshot, request)
	if demand.Action != ActionLoad || demand.GPUs[0] != "gpu-1" {
		t.Fatalf("demand decision=%+v, want eviction of lower-demand resident on gpu-1", demand)
	}

	instances[1].Demand = 10
	tie := (PhysicalPlanner{EvictionPolicy: "demand"}).Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
	if tie.Action != ActionLoad || tie.GPUs[0] != "gpu-0" {
		t.Fatalf("equal demand did not preserve LRU: %+v", tie)
	}
}

func TestPlacement_DemandRetentionReleasesAtSixtySeconds(t *testing.T) {
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 12 * placementGiB}, {UUID: "gpu-1", Rank: 1, Capacity: 12 * placementGiB}}
	instances := []Instance{
		{Key: "valuable", LogicalID: "valuable", Signature: placementSignature(), State: InstanceReady, Vector: []int64{8 * placementGiB, 0}, Demand: 5, LastActive: placementAgo(10)},
		{Key: "busy", LogicalID: "busy", Signature: placementSignature(), State: InstanceSaturated, Vector: []int64{0, 8 * placementGiB}, Demand: 1, Active: 1, LastActive: placementAgo(1)},
	}
	request := Request{LogicalID: "target", Signature: placementSignature(), Single: 8 * placementGiB}
	planner := PhysicalPlanner{EvictionPolicy: "demand"}
	decision := planner.Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
	if decision.Action != ActionWait || decision.Reason != ReasonRetainedByDemand {
		t.Fatalf("retained victim decision=%+v, want wait/retained-by-demand", decision)
	}
	decision = planner.Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances, WaitAge: 60 * time.Second}, request)
	if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle {
		t.Fatalf("aged request decision=%+v, want eviction after 60s", decision)
	}
	if decision.GPUs[0] != "gpu-0" {
		t.Fatalf("after retention expires, got %+v; want busy gpu-1 retained", decision)
	}

	instances[1].Active = 0
	instances[1].State = InstanceReady
	decision = planner.Plan(placementNow, Snapshot{GPUs: gpus, Instances: instances}, request)
	if decision.Action != ActionLoad || decision.GPUs[0] != "gpu-1" {
		t.Fatalf("when lower-demand model is idle, got %+v; want eviction from gpu-1", decision)
	}
}

func TestPlacement_RetainedDemandWaitIsClaimable(t *testing.T) {
	if !claimableWait(Decision{Action: ActionWait, Reason: ReasonRetainedByDemand}) {
		t.Fatal("retained-by-demand wait must participate in head claim")
	}
	gpus := []GPU{{UUID: "gpu-0", Rank: 0, Capacity: 12 * placementGiB}, {UUID: "gpu-1", Rank: 1, Capacity: 12 * placementGiB}}
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		{Key: "frequent", LogicalID: "frequent", Signature: placementSignature(), State: InstanceReady, Vector: []int64{8 * placementGiB, 0}, Demand: 5},
		{Key: "busy", LogicalID: "busy", Signature: placementSignature(), State: InstanceSaturated, Vector: []int64{0, 8 * placementGiB}, Demand: 1, Active: 1},
	}}
	req := Request{LogicalID: "target", Signature: placementSignature(), Single: 8 * placementGiB}
	decision := (PhysicalPlanner{EvictionPolicy: "demand"}).Plan(placementNow, snapshot, req)
	if decision.Reason != ReasonRetainedByDemand {
		t.Fatalf("decision=%+v, want retained wait", decision)
	}
	if need := placementClaimNeed(req, decision, snapshot); len(need) == 0 {
		t.Fatal("retained wait did not reserve a feasible GPU for the queue head")
	}
}
