package scheduler

import (
	"reflect"
	"testing"
	"time"
)

const replicaGiB int64 = 1 << 30

var replicaNow = time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)

func replicaSignature() ProcessSignature {
	return ProcessSignature{Weights: "model.gguf", Quantization: "q4", Backend: "cuda", Context: 4096}
}

func replicaOtherSignature() ProcessSignature {
	return ProcessSignature{Weights: "model.gguf", Quantization: "q8", Backend: "cuda", Context: 4096}
}

func replicaGPUs() []GPU {
	return []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 24 * replicaGiB, Margin: 1 * replicaGiB},
		{UUID: "gpu-1", Rank: 1, Capacity: 24 * replicaGiB, Margin: 1 * replicaGiB},
	}
}

func replicaThreeGPUs() []GPU {
	return append(replicaGPUs(), GPU{UUID: "gpu-2", Rank: 2, Capacity: 24 * replicaGiB, Margin: 1 * replicaGiB})
}

func replicaVector(gpus []GPU, values map[string]int64) []int64 {
	vector := make([]int64, len(gpus))
	for i, gpu := range gpus {
		vector[i] = values[gpu.UUID]
	}
	return vector
}

func replicaAgo(minutes int) time.Time {
	return replicaNow.Add(-time.Duration(minutes) * time.Minute)
}

func replicaInstance(key, logical string, vector []int64, state InstanceState, active int, protected, committed bool, lastActive time.Time) Instance {
	return Instance{
		Key:        key,
		LogicalID:  logical,
		Signature:  replicaSignature(),
		State:      state,
		Vector:     vector,
		Active:     active,
		Protected:  protected,
		Committed:  committed,
		LastActive: lastActive,
	}
}

func replicaFresh(percent float64) Utilization {
	return Utilization{Percent: percent, SampledAt: replicaNow.Add(-time.Second), Valid: true}
}

func replicaStale(percent float64) Utilization {
	return Utilization{Percent: percent, SampledAt: replicaNow.Add(-time.Minute), Valid: true}
}

type replicaExpectation struct {
	action  Action
	reason  Reason
	inst    string
	gpus    []string
	vector  []int64
	victims int
}

func checkReplicaDecision(t *testing.T, got Decision, want replicaExpectation) {
	t.Helper()
	if got.Action != want.action || got.Reason != want.reason {
		t.Fatalf("got %s/%s (%q), want %s/%s", got.Action, got.Reason, got.Detail, want.action, want.reason)
	}
	if got.Instance != want.inst {
		t.Fatalf("got instance %q, want %q", got.Instance, want.inst)
	}
	if !reflect.DeepEqual(got.GPUs, want.gpus) {
		t.Fatalf("got GPUs %v, want %v", got.GPUs, want.gpus)
	}
	if !reflect.DeepEqual(got.Vector, want.vector) {
		t.Fatalf("got vector %v, want %v", got.Vector, want.vector)
	}
	if len(got.Victims) != want.victims {
		t.Fatalf("got %d victims, want %d", len(got.Victims), want.victims)
	}
}

func replicaRequest() Request {
	return Request{LogicalID: "logical-a", Signature: replicaSignature(), Single: 10 * replicaGiB}
}

// TestReplica_DisabledDelegatesToPlan covers D11 remaining in force: maxReplicas
// 0 and 1 must return exactly Plan's decision, even when another GPU is empty.
func TestReplica_DisabledDelegatesToPlan(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		replicaInstance("m", "logical-a", vector, InstanceSaturated, 2, false, false, replicaAgo(5)),
	}}
	planner := PhysicalPlanner{}
	want := planner.Plan(replicaNow, snapshot, replicaRequest())
	if want.Action != ActionWait || want.Reason != ReasonCompatibleSaturated {
		t.Fatalf("baseline Plan = %s/%s, want wait/%s", want.Action, want.Reason, ReasonCompatibleSaturated)
	}

	for _, maxReplicas := range []int{0, 1} {
		got := planner.PlanReplicas(replicaNow, snapshot, replicaRequest(), maxReplicas)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("maxReplicas=%d got %+v, want Plan's %+v", maxReplicas, got, want)
		}
	}
}

func TestReplica_InvalidMaxReplicas(t *testing.T) {
	tests := []struct {
		name        string
		maxReplicas int
	}{
		{name: "negative", maxReplicas: -1},
		{name: "negative large", maxReplicas: -7},
		{name: "above supported maximum", maxReplicas: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: replicaGPUs()}, replicaRequest(), tc.maxReplicas)
			checkReplicaDecision(t, got, replicaExpectation{action: ActionReject, reason: ReasonInvalidInput})
		})
	}
}

func TestReplica_InvalidSnapshot(t *testing.T) {
	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{}, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReject, reason: ReasonInvalidInput})
}

// TestReplica_ColdRequestUsesPlanFirstLoad covers the first replica: with no
// compatible resident, Plan performs the ordinary cold load.
func TestReplica_ColdRequestUsesPlanFirstLoad(t *testing.T) {
	gpus := replicaGPUs()
	snapshot := Snapshot{GPUs: gpus}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{
		action: ActionLoad,
		reason: ReasonDirectSingle,
		gpus:   []string{"gpu-0"},
		vector: []int64{10 * replicaGiB, 0},
	})
}

// TestReplica_LoadingAndCommittedCoalesce covers coalescing: a loading or
// committed instance absorbs the request instead of starting another copy.
func TestReplica_LoadingAndCommittedCoalesce(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})

	tests := []struct {
		name string
		inst Instance
		want replicaExpectation
	}{
		{
			name: "loading",
			inst: replicaInstance("m", "logical-a", vector, InstanceLoading, 0, false, false, replicaAgo(5)),
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleLoading, inst: "m"},
		},
		{
			name: "committed ready",
			inst: replicaInstance("m", "logical-a", vector, InstanceReady, 0, false, true, replicaAgo(5)),
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleCommitted, inst: "m"},
		},
		{
			name: "committed loading",
			inst: replicaInstance("m", "logical-a", vector, InstanceLoading, 0, false, true, replicaAgo(5)),
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleCommitted, inst: "m"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{tc.inst}}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, tc.want)
		})
	}
}

// TestReplica_ServingInstanceStartsSecondReplica covers both a ready instance
// that is saturated and has active requests.
func TestReplica_ServingInstanceStartsSecondReplica(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})

	tests := []struct {
		name   string
		state  InstanceState
		active int
	}{
		{name: "saturated", state: InstanceSaturated, active: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
				replicaInstance("m", "logical-a", vector, tc.state, tc.active, false, false, replicaAgo(5)),
			}}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, replicaExpectation{
				action: ActionLoad,
				reason: ReasonDirectSingle,
				gpus:   []string{"gpu-1"},
				vector: []int64{0, 10 * replicaGiB},
			})
		})
	}
}

func TestReplica_ChoosesLowerMeasuredServiceETA(t *testing.T) {
	gpus := replicaGPUs()
	primary := replicaInstance("m", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(10))
	primary.ServiceTime = 10 * time.Second
	replica := replicaInstance(ReplicaKey("m"), "logical-a", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5))
	replica.ServiceTime = time.Second
	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: gpus, Instances: []Instance{primary, replica}}, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: ReplicaKey("m")})
}

// TestReplica_NoSpareReusesOrWaits covers the fallback: without an empty GPU a
// ready instance keeps serving, while a saturated one is waited on.
func TestReplica_NoSpareReusesOrWaits(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	other := replicaInstance("other", "logical-b", replicaVector(gpus, map[string]int64{"gpu-1": 20 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(30))

	tests := []struct {
		name   string
		state  InstanceState
		active int
		want   replicaExpectation
	}{
		{
			name:   "ready serving reuses",
			state:  InstanceReady,
			active: 1,
			want:   replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"},
		},
		{
			name:   "saturated waits",
			state:  InstanceSaturated,
			active: 2,
			want:   replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "m"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
				replicaInstance("m", "logical-a", vector, tc.state, tc.active, false, false, replicaAgo(5)),
				other,
			}}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, tc.want)
		})
	}
}

// TestReplica_PrefersIdleReadyReplica guards against preferring a busy replica
// just because it has a lower rank.
func TestReplica_PrefersIdleReadyReplica(t *testing.T) {
	gpus := replicaGPUs()
	busy := replicaInstance("busy", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 2, false, false, replicaAgo(5))
	idle := replicaInstance("idle", "logical-a", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(2))

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: gpus, Instances: []Instance{busy, idle}}, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "idle"})
}

func TestReplica_TwoReadyChoosesFewestActiveThenRank(t *testing.T) {
	gpus := replicaGPUs()

	tests := []struct {
		name     string
		first    Instance
		second   Instance
		wantInst string
	}{
		{
			name:     "fewest active wins over rank",
			first:    replicaInstance("a", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 2, false, false, replicaAgo(5)),
			second:   replicaInstance("b", "logical-a", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5)),
			wantInst: "b",
		},
		{
			name:     "equal active breaks by configured rank",
			first:    replicaInstance("a", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5)),
			second:   replicaInstance("b", "logical-a", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5)),
			wantInst: "a",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{tc.first, tc.second}}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: tc.wantInst})
		})
	}
}

// TestReplica_ReadyServingReusedWhileAnotherLoads covers a third query: an
// already ready, non-saturated instance serves it instead of blocking on the
// loading replica, and no third launch happens.
func TestReplica_ReadyServingReusedWhileAnotherLoads(t *testing.T) {
	gpus := replicaThreeGPUs()
	vec0 := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	vec1 := replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB})

	tests := []struct {
		name      string
		instances []Instance
		wantInst  string
	}{
		{
			name: "one ready serving",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 1, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceLoading, 0, false, false, replicaAgo(5)),
			},
			wantInst: "a",
		},
		{
			name: "two ready serving picks the fewest active",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 2, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceReady, 1, false, false, replicaAgo(5)),
				replicaInstance("c", "logical-a", replicaVector(gpus, map[string]int64{"gpu-2": 10 * replicaGiB}), InstanceLoading, 0, false, false, replicaAgo(5)),
			},
			wantInst: "b",
		},
		{
			name: "another loading and committed",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 1, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceLoading, 0, false, true, replicaAgo(5)),
			},
			wantInst: "a",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: tc.instances}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: tc.wantInst})
		})
	}
}

// TestReplica_ReversedGPUOrder covers rank-based selection when the snapshot
// slice order is reversed relative to the configured GPU ranks.
func TestReplica_ReversedGPUOrder(t *testing.T) {
	gpus := []GPU{
		{UUID: "gpu-1", Rank: 0, Capacity: 24 * replicaGiB, Margin: 1 * replicaGiB},
		{UUID: "gpu-0", Rank: 1, Capacity: 24 * replicaGiB, Margin: 1 * replicaGiB},
	}

	t.Run("second replica goes to the lower-ranked empty GPU", func(t *testing.T) {
		serving := replicaInstance("m", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceSaturated, 1, false, false, replicaAgo(5))
		snapshot := Snapshot{GPUs: gpus, Instances: []Instance{serving}}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{
			action: ActionLoad,
			reason: ReasonDirectSingle,
			gpus:   []string{"gpu-1"},
			vector: []int64{10 * replicaGiB, 0},
		})
	})

	t.Run("ready tie uses configured rank not slice order", func(t *testing.T) {
		late := replicaInstance("late", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5))
		early := replicaInstance("early", "logical-a", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5))
		snapshot := Snapshot{GPUs: gpus, Instances: []Instance{late, early}}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "early"})
	})
}

// TestReplica_NeverDuplicatesSplit covers split instances and split requests.
func TestReplica_NeverDuplicatesSplit(t *testing.T) {
	gpus := replicaGPUs()
	splitVector := replicaVector(gpus, map[string]int64{"gpu-0": 6 * replicaGiB, "gpu-1": 6 * replicaGiB})
	singleVector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})

	tests := []struct {
		name string
		inst Instance
		req  Request
		want replicaExpectation
	}{
		{
			name: "split ready serving reuses",
			inst: replicaInstance("m", "logical-a", splitVector, InstanceReady, 1, false, false, replicaAgo(5)),
			req:  replicaRequest(),
			want: replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"},
		},
		{
			name: "split saturated waits",
			inst: replicaInstance("m", "logical-a", splitVector, InstanceSaturated, 1, false, false, replicaAgo(5)),
			req:  replicaRequest(),
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "m"},
		},
		{
			name: "split-only request does not start a second process",
			inst: replicaInstance("m", "logical-a", singleVector, InstanceSaturated, 1, false, false, replicaAgo(5)),
			req:  Request{LogicalID: "logical-a", Signature: replicaSignature(), Split: []int64{6 * replicaGiB, 6 * replicaGiB}},
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "m"},
		},
		{
			name: "single resident with split fallback still starts second",
			inst: replicaInstance("m", "logical-a", singleVector, InstanceSaturated, 1, false, false, replicaAgo(5)),
			req:  Request{LogicalID: "logical-a", Signature: replicaSignature(), Single: 10 * replicaGiB, Split: []int64{6 * replicaGiB, 6 * replicaGiB}},
			want: replicaExpectation{
				action: ActionLoad,
				reason: ReasonDirectSingle,
				gpus:   []string{"gpu-1"},
				vector: []int64{0, 10 * replicaGiB},
			},
		},
		{
			name: "split resident with single fallback is not duplicated",
			inst: replicaInstance("m", "logical-a", splitVector, InstanceReady, 1, false, false, replicaAgo(5)),
			req:  Request{LogicalID: "logical-a", Signature: replicaSignature(), Single: 10 * replicaGiB, Split: []int64{6 * replicaGiB, 6 * replicaGiB}},
			want: replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: []Instance{tc.inst}}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, tc.req, 2)
			checkReplicaDecision(t, got, tc.want)
		})
	}
}

func TestReplica_OccupiedGPUIsNotSpare(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	other := replicaInstance("other", "logical-b", replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(30))

	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		replicaInstance("m", "logical-a", vector, InstanceReady, 1, false, false, replicaAgo(5)),
		other,
	}}
	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
}

func TestReplica_ReservationBlocksSecondReplica(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	snapshot := Snapshot{
		GPUs:      gpus,
		Instances: []Instance{replicaInstance("m", "logical-a", vector, InstanceSaturated, 1, false, false, replicaAgo(5))},
		Reservations: []Reservation{
			{Key: "pending", Vector: replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB})},
		},
	}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "m"})
}

// TestReplica_ReservationSharingInstanceKeyIsNotDoubleCounted ensures a
// reservation already represented by its resident does not consume the spare
// GPU or corrupt the availability accounting.
func TestReplica_ReservationSharingInstanceKeyIsNotDoubleCounted(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	snapshot := Snapshot{
		GPUs:      gpus,
		Instances: []Instance{replicaInstance("m", "logical-a", vector, InstanceSaturated, 1, false, false, replicaAgo(5))},
		Reservations: []Reservation{
			{Key: "m", Vector: replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})},
		},
	}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{
		action: ActionLoad,
		reason: ReasonDirectSingle,
		gpus:   []string{"gpu-1"},
		vector: []int64{0, 10 * replicaGiB},
	})
}

func TestReplica_SecondReplicaRequiresDirectFit(t *testing.T) {
	gpus := replicaGPUs()
	gpus[1].External = 20 * replicaGiB
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		replicaInstance("m", "logical-a", vector, InstanceReady, 1, false, false, replicaAgo(5)),
	}}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
}

func TestReplica_SecondReplicaRequiresInactiveGPU(t *testing.T) {
	gpus := replicaGPUs()
	gpus[1].Active = true
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		replicaInstance("m", "logical-a", vector, InstanceReady, 1, false, false, replicaAgo(5)),
	}}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
}

// TestReplica_StaleUtilization covers stale samples: they must not hide GPU
// activity, and without comparable samples the first load falls back to rank.
func TestReplica_StaleUtilization(t *testing.T) {
	t.Run("stale sample does not hide activity", func(t *testing.T) {
		gpus := replicaGPUs()
		gpus[1].Active = true
		gpus[1].Utilization = replicaStale(0)
		vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
		snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
			replicaInstance("m", "logical-a", vector, InstanceReady, 1, false, false, replicaAgo(5)),
		}}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
	})

	t.Run("stale utilization falls back to rank on first load", func(t *testing.T) {
		gpus := replicaGPUs()
		gpus[0].Utilization = replicaStale(90)
		gpus[1].Utilization = replicaFresh(5)
		snapshot := Snapshot{GPUs: gpus}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{
			action: ActionLoad,
			reason: ReasonDirectSingle,
			gpus:   []string{"gpu-0"},
			vector: []int64{10 * replicaGiB, 0},
		})
	})
}

// TestReplica_NoEvictionForReplication ensures replication never returns a load
// plan with victims, even when eviction would make the second GPU fit.
func TestReplica_NoEvictionForReplication(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	victim := replicaInstance("old", "logical-b", replicaVector(gpus, map[string]int64{"gpu-1": 20 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(60))

	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		replicaInstance("m", "logical-a", vector, InstanceSaturated, 2, false, false, replicaAgo(5)),
		victim,
	}}
	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "m"})
}

// TestReplica_NeverMoreThanTwo covers concurrent overflow with a third GPU
// empty: existing ready/loading/committed instances already fill the budget.
func TestReplica_NeverMoreThanTwo(t *testing.T) {
	gpus := replicaThreeGPUs()
	vec0 := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	vec1 := replicaVector(gpus, map[string]int64{"gpu-1": 10 * replicaGiB})

	tests := []struct {
		name      string
		instances []Instance
		want      replicaExpectation
	}{
		{
			name: "two ready serving",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 2, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceReady, 1, false, false, replicaAgo(5)),
			},
			want: replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "b"},
		},
		{
			name: "two saturated",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceSaturated, 2, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceSaturated, 1, false, false, replicaAgo(5)),
			},
			want: replicaExpectation{action: ActionWait, reason: ReasonCompatibleSaturated, inst: "b"},
		},
		{
			name: "ready plus loading serves from ready",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 1, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceLoading, 0, false, false, replicaAgo(5)),
			},
			want: replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "a"},
		},
		{
			name: "ready plus committed",
			instances: []Instance{
				replicaInstance("a", "logical-a", vec0, InstanceReady, 1, false, false, replicaAgo(5)),
				replicaInstance("b", "logical-a", vec1, InstanceReady, 0, false, true, replicaAgo(5)),
			},
			want: replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "a"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := Snapshot{GPUs: gpus, Instances: tc.instances}
			got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
			checkReplicaDecision(t, got, tc.want)
		})
	}
}

func TestReplica_MismatchedProcessSignatureRejected(t *testing.T) {
	gpus := replicaGPUs()
	vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
	inst := replicaInstance("m", "logical-a", vector, InstanceReady, 0, false, false, replicaAgo(5))
	inst.Signature = replicaOtherSignature()

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: gpus, Instances: []Instance{inst}}, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReject, reason: ReasonContextMismatch})
}

// TestReplica_ReadyReuseIgnoresUnrelatedPressure checks that capacity pressure
// on another GPU does not prevent reuse of a healthy ready instance.
func TestReplica_ReadyReuseIgnoresUnrelatedPressure(t *testing.T) {
	gpus := replicaGPUs()
	over := replicaInstance("over", "logical-b", replicaVector(gpus, map[string]int64{"gpu-1": 30 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(10))
	reusable := replicaInstance("m", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 0, false, false, replicaAgo(5))

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: gpus, Instances: []Instance{reusable, over}}, replicaRequest(), 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
}

func TestReplica_ExternalPressure(t *testing.T) {
	t.Run("external bytes block the spare GPU", func(t *testing.T) {
		gpus := replicaGPUs()
		gpus[1].External = 23 * replicaGiB
		vector := replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB})
		snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
			replicaInstance("m", "logical-a", vector, InstanceReady, 1, false, false, replicaAgo(5)),
		}}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{action: ActionReuse, reason: ReasonCompatibleReady, inst: "m"})
	})

	t.Run("no plan reports external pressure", func(t *testing.T) {
		gpus := replicaGPUs()
		gpus[1].External = 23 * replicaGiB
		other := replicaInstance("other", "logical-b", replicaVector(gpus, map[string]int64{"gpu-0": 20 * replicaGiB}), InstanceReady, 0, true, false, replicaAgo(10))
		snapshot := Snapshot{GPUs: gpus, Instances: []Instance{other}}

		got := (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), 2)
		checkReplicaDecision(t, got, replicaExpectation{action: ActionWait, reason: ReasonExternalPressure})
	})
}

func TestReplica_NoFitWithoutResidentRejects(t *testing.T) {
	gpus := replicaGPUs()
	req := Request{LogicalID: "logical-a", Signature: replicaSignature(), Single: 100 * replicaGiB}

	got := (PhysicalPlanner{}).PlanReplicas(replicaNow, Snapshot{GPUs: gpus}, req, 2)
	checkReplicaDecision(t, got, replicaExpectation{action: ActionReject, reason: ReasonImpossible})
}

func TestReplica_DoesNotMutateSnapshot(t *testing.T) {
	gpus := replicaGPUs()
	gpus[0].Utilization = replicaFresh(10)
	inst := replicaInstance("m", "logical-a", replicaVector(gpus, map[string]int64{"gpu-0": 10 * replicaGiB}), InstanceReady, 1, false, false, replicaAgo(5))
	reservation := Reservation{Key: "pending", Vector: replicaVector(gpus, map[string]int64{"gpu-1": 2 * replicaGiB})}
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{inst}, Reservations: []Reservation{reservation}}
	before := replicaCloneSnapshot(snapshot)

	for _, maxReplicas := range []int{0, 1, 2} {
		_ = (PhysicalPlanner{}).PlanReplicas(replicaNow, snapshot, replicaRequest(), maxReplicas)
		if !reflect.DeepEqual(snapshot, before) {
			t.Fatalf("maxReplicas=%d mutated snapshot: got %+v, want %+v", maxReplicas, snapshot, before)
		}
	}
}

func replicaCloneSnapshot(snapshot Snapshot) Snapshot {
	clone := Snapshot{GPUs: append([]GPU(nil), snapshot.GPUs...)}
	for _, inst := range snapshot.Instances {
		copied := inst
		copied.Vector = append([]int64(nil), inst.Vector...)
		clone.Instances = append(clone.Instances, copied)
	}
	for _, reservation := range snapshot.Reservations {
		copied := reservation
		copied.Vector = append([]int64(nil), reservation.Vector...)
		clone.Reservations = append(clone.Reservations, copied)
	}
	return clone
}
