package scheduler

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

func transitionFIFO(t *testing.T, models map[string]PlacementModel, now *time.Time) (*FIFO, *evictionEffects) {
	t.Helper()
	f := newEvictionEffects(placementFreshGPUs(*now))
	s := newEvictionFIFO(t, f, models, now, 0)
	return s, f
}

func finishTransitionLoad(t *testing.T, s *FIFO, f *evictionEffects, index int) {
	t.Helper()
	start := f.starts[index]
	f.setState(start.model, process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation})
}

func TestFIFO_PlacementForceRelocatesIdleSingleCopy(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)

	req := reqChWithPlacement("m", "force", "gpu-1")
	s.OnRequest(req)
	if len(f.stops) != 1 || len(f.stops[0].ids) != 1 || f.stops[0].ids[0] != "m" {
		t.Fatalf("stops = %+v, want one stop of the incompatible source", f.stops)
	}
	if len(f.starts) != 1 || f.starts[0].model != "m" || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("starts = %+v, want one replacement on gpu-1", f.starts)
	}
	finishTransitionLoad(t, s, f, 0)
	if f.served("m") != 1 {
		t.Fatalf("served = %d, want 1", f.served("m"))
	}
}

func TestFIFO_PlacementPolicyForceRelocatesOnNextRequest(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	model.Policy = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-1"}}
	s.placement.cfg.Models["m"] = model
	if len(f.stops) != 0 || len(f.starts) != 0 {
		t.Fatal("changing the policy moved a resident without a request")
	}
	s.OnRequest(reqCh("m"))
	if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("next request did not relocate the resident: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementAutoAndPreferNeverRelocate(t *testing.T) {
	for _, mode := range []string{"auto", "prefer"} {
		t.Run(mode, func(t *testing.T) {
			now := placementNow
			model := placementModel(10 * placementGiB)
			s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
			seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
			req := reqCh("m")
			if mode == "prefer" {
				req.PlacementMode, req.GPUUUIDs = mode, []string{"gpu-1"}
			} else {
				req.PlacementMode = mode
			}
			s.OnRequest(req)
			if len(f.stops) != 0 || len(f.starts) != 0 || len(f.grants) != 1 || f.grants[0].model != "m" {
				t.Fatalf("%s unexpectedly relocated or missed the resident: stops=%+v starts=%+v grants=%+v", mode, f.stops, f.starts, f.grants)
			}
		})
	}
}

func TestFIFO_PlacementForceWaitsForActiveCopyBeforeRelocation(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	s.OnRequest(reqCh("m"))
	finishTransitionLoad(t, s, f, 0)
	req := reqChWithPlacement("m", "force", "gpu-1")
	s.OnRequest(req)
	if len(f.stops) != 0 || len(f.starts) != 1 || len(s.queued) != 1 {
		t.Fatalf("active source was interrupted or target started early: stops=%+v starts=%+v queue=%d", f.stops, f.starts, len(s.queued))
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.stops) != 1 || len(f.starts) != 2 || f.starts[1].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("source did not relocate after its request drained: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementCombinedGPUAndContextTransitionIsOneReload(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.placement.residents["m"].signature.Context = 4096
	req := reqChWithPlacement("m", "force", "gpu-1")
	req.ContextTokens = 8192
	s.OnRequest(req)
	if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-1" || f.starts[0].plan.Context != 8192 {
		t.Fatalf("combined override used more than one transition or missed its target: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementImpossibleDestinationKeepsSource(t *testing.T) {
	now := placementNow
	model := placementModel(30 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.stops) != 0 || len(f.starts) != 0 || f.errored("m") != 1 {
		t.Fatalf("impossible target must fail without unloading: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
	}
	if s.placement.residents["m"] == nil {
		t.Fatal("source resident was removed for an impossible destination")
	}
}

func TestFIFO_PlacementAutoImpossibleStillRejectsWithoutUnloading(t *testing.T) {
	now := placementNow
	models := map[string]PlacementModel{
		"m":     placementModel(30 * placementGiB),
		"other": placementModel(10 * placementGiB),
	}
	s, f := transitionFIFO(t, models, &now)
	seedEvictionResident(s, f, "other", "other", 10*placementGiB, 0, now)
	s.OnRequest(reqCh("m"))
	if f.errored("m") != 1 || len(f.stops) != 0 || len(f.starts) != 0 {
		t.Fatalf("impossible auto request should reject without stopping/loading: grants=%+v stops=%+v starts=%+v", f.grants, f.stops, f.starts)
	}
	if s.placement.residents["other"] == nil {
		t.Fatal("impossible auto request removed the unrelated resident")
	}
}

func TestTemporaryCapacityWouldFreeNonProtectedResidents(t *testing.T) {
	makeSnapshot := func() Snapshot {
		return Snapshot{
			GPUs: []GPU{{UUID: "gpu-0", Capacity: 10 * placementGiB, Utilization: placementFresh(0)}},
			Instances: []Instance{{
				Key: "held", LogicalID: "held", Signature: placementSignature(),
				State: InstanceReady, Vector: []int64{10 * placementGiB},
			}},
		}
	}
	planner := PhysicalPlanner{}
	request := Request{LogicalID: "target", Signature: placementSignature(), Single: 10 * placementGiB}
	tests := []struct {
		name   string
		mutate func(*Instance)
		want   bool
	}{
		{name: "active", mutate: func(i *Instance) { i.Active = 1 }, want: true},
		{name: "committed load", mutate: func(i *Instance) { i.Committed = true; i.State = InstanceLoading }, want: true},
		{name: "transitioning", mutate: func(i *Instance) { i.Protected = true; i.Transitioning = true }, want: true},
		{name: "draining", mutate: func(i *Instance) { i.Draining = true }, want: true},
		{name: "configured protected", mutate: func(i *Instance) { i.Protected = true; i.ConfiguredProtected = true }, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot := makeSnapshot()
			tt.mutate(&snapshot.Instances[0])
			if got := temporaryCapacityWouldFreePlacement(planner, placementNow, snapshot, request); got != tt.want {
				t.Fatalf("temporaryCapacityWouldFreePlacement() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestFIFO_PlacementTemporaryDestinationWaitsWithoutUnloading(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	f.gpus[1].External = 14 * placementGiB
	req := reqChWithPlacement("m", "force", "gpu-1")
	s.OnRequest(req)
	if len(f.stops) != 0 || len(f.starts) != 0 || len(s.queued) != 1 {
		t.Fatalf("temporary pressure unloaded the source: stops=%+v starts=%+v queue=%d", f.stops, f.starts, len(s.queued))
	}
	f.gpus[1].External = 0
	s.drainQueuePlacement()
	if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("request did not transition after capacity became available: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementForeignClaimBlocksTransitionAndCancelReleasesBarrier(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	claimOwner := make(chan HandlerResp, 1)
	s.placement.claim = &placementClaim{respond: claimOwner, canonical: "older", need: map[string]int64{"gpu-1": 1}}
	req := reqChWithPlacement("m", "force", "gpu-1")
	wait, handled := s.prepareContextTransition(req, "m", now)
	if !wait || !handled || len(f.stops) != 0 || len(f.starts) != 0 {
		t.Fatalf("foreign claim did not block safely: wait=%t handled=%t stops=%+v starts=%+v", wait, handled, f.stops, f.starts)
	}
	s.reserved["m"] = 1
	s.queued = append(s.queued, req)
	s.OnCancel(req)
	if len(s.queued) != 0 || len(s.placement.contextTransitions) != 0 || s.placement.residents["m"].transitioning {
		t.Fatalf("cancellation leaked transition state: queue=%d transitions=%+v resident=%+v", len(s.queued), s.placement.contextTransitions, s.placement.residents["m"])
	}
}

func TestFIFO_PlacementActiveTransitionCancellationAndTimeoutKeepSource(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		s.OnRequest(reqCh("m"))
		finishTransitionLoad(t, s, f, 0)
		req := reqChWithPlacement("m", "force", "gpu-1")
		s.OnRequest(req)
		s.OnCancel(req)
		if len(f.stops) != 0 || len(f.starts) != 1 || len(s.queued) != 0 || len(s.placement.contextTransitions) != 0 {
			t.Fatalf("cancel did not release an active transition: stops=%+v starts=%+v queue=%d transitions=%+v", f.stops, f.starts, len(s.queued), s.placement.contextTransitions)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		s.placement.cfg.QueueTimeout = time.Second
		s.OnRequest(reqCh("m"))
		finishTransitionLoad(t, s, f, 0)
		req := reqChWithPlacement("m", "force", "gpu-1")
		s.OnRequest(req)
		now = now.Add(2 * time.Second)
		s.OnPlacementTimer()
		if len(f.stops) != 0 || len(f.starts) != 1 || len(s.queued) != 0 || len(s.placement.contextTransitions) != 0 || f.errored("m") != 1 {
			t.Fatalf("timeout leaked or executed transition: stops=%+v starts=%+v queue=%d transitions=%+v grants=%+v", f.stops, f.starts, len(s.queued), s.placement.contextTransitions, f.grants)
		}
	})
}

func TestFIFO_PlacementTransitionStopAndLoadFailuresAreControlled(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		f.stopErr["m"] = true
		seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
		s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
		resident := s.placement.residents["m"]
		if len(f.starts) != 0 || f.errored("m") != 1 || resident == nil || resident.state != InstanceSaturated {
			t.Fatalf("unconfirmed stop lost accounting or started destination: starts=%+v resident=%+v grants=%+v", f.starts, resident, f.grants)
		}
	})
	t.Run("load", func(t *testing.T) {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
		s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
		if len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-1" {
			t.Fatalf("target load not started: %+v", f.starts)
		}
		start := f.starts[0]
		f.setState(start.model, process.StateStopped)
		s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation, Err: errors.New("target load failed")})
		if f.errored("m") != 1 || s.placement.residents[start.model] != nil || len(s.placement.contextTransitions) != 0 {
			t.Fatalf("failed target load left stale transition state: grants=%+v residents=%+v transitions=%+v", f.grants, s.placement.residents, s.placement.contextTransitions)
		}
	})
}

func TestFIFO_PlacementReplicaPreferredBeforeTransition(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	model.MaxReplicas = 2
	model.ReplicaQueueThreshold = 1
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.stops) != 0 || len(f.starts) != 1 || f.starts[0].model != ReplicaKey("m") || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("admitted replica was not created before relocating source: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementContextReplicaAdmittedBeforeReload(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	model.MaxReplicas = 2
	model.ReplicaQueueThreshold = 1
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.placement.residents["m"].signature.Context = 4096
	req := reqCh("m")
	req.ContextTokens = 8192
	s.OnRequest(req)
	if len(f.stops) != 0 || len(f.starts) != 1 || f.starts[0].model != ReplicaKey("m") || f.starts[0].plan.Context != 8192 {
		t.Fatalf("admitted context replica was not created before source reload: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementReplicaMovesOnlyWhenAdmissionDeclines(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	model.MaxReplicas = 2
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].model != "m" || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("without replica admission the source should be relocated: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementForceReusesCompatibleReplicaBeforeMoving(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	model.MaxReplicas = 2
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	key := ReplicaKey("m")
	vector := []int64{0, 10 * placementGiB}
	f.setState(key, process.StateReady)
	s.placement.residents[key] = &placementResident{key: key, logicalID: "m", signature: placementSignature(), vector: vector, state: InstanceReady}
	s.placement.logicalByPhysical[key] = "m"
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.stops) != 0 || len(f.starts) != 0 || len(f.grants) == 0 || f.grants[len(f.grants)-1].model != key {
		t.Fatalf("compatible replica was not reused: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
	}
}

func TestFIFO_PlacementSplitAndSingleDestinationsTransition(t *testing.T) {
	t.Run("split to single", func(t *testing.T) {
		now := placementNow
		f := newEvictionEffects(fifoReplicaGPUs(now, 3))
		model := placementModel(10 * placementGiB)
		model.Request.Split = []int64{5 * placementGiB, 5 * placementGiB, 0}
		model.Policy = PlacementPolicy{Mode: "split", GPUs: []string{"gpu-0", "gpu-1"}}
		s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": model}, &now, 0)
		f.setState("m", process.StateReady)
		s.placement.residents["m"] = &placementResident{key: "m", logicalID: "m", signature: placementSignature(), vector: append([]int64(nil), model.Request.Split...), state: InstanceReady}
		s.placement.logicalByPhysical["m"] = "m"
		req := reqChWithPlacement("m", "force", "gpu-2")
		s.OnRequest(req)
		if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-2" {
			t.Fatalf("split resident did not move to strict single target: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
		}
	})
	t.Run("single to split", func(t *testing.T) {
		now := placementNow
		f := newEvictionEffects(fifoReplicaGPUs(now, 3))
		model := placementModel(10 * placementGiB)
		model.Request.Split = []int64{5 * placementGiB, 5 * placementGiB, 0}
		model.Policy = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-2"}}
		s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": model}, &now, 0)
		seedEvictionResident(s, f, "m", "m", 10*placementGiB, 2, now)
		s.OnRequest(reqChWithPlacement("m", "split", "gpu-0", "gpu-1"))
		if len(f.stops) != 1 || len(f.starts) != 1 || len(f.starts[0].plan.GPUs) != 2 {
			t.Fatalf("single resident did not transition to split target: stops=%+v starts=%+v", f.stops, f.starts)
		}
	})
}

func TestFIFO_PlacementStrictSplitRequiresExactResidentVector(t *testing.T) {
	const single = 20 * placementGiB
	split := []int64{11500 << 20, 11500 << 20}
	t.Run("request split cannot reuse single copy on overlapping GPU", func(t *testing.T) {
		now := placementNow
		model := placementModel(single)
		model.Request.Split = append([]int64(nil), split...)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		seedEvictionResident(s, f, "m", "m", single, 0, now)
		s.OnRequest(reqChWithPlacement("m", "split", "gpu-0", "gpu-1"))
		if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.Reason != ReasonDirectSplit {
			t.Fatalf("single resident was reused instead of strictly split: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
		}
	})
	t.Run("persistent split policy cannot reuse single copy", func(t *testing.T) {
		now := placementNow
		model := placementModel(single)
		model.Request.Split = append([]int64(nil), split...)
		model.Policy = PlacementPolicy{Mode: "split", GPUs: []string{"gpu-0", "gpu-1"}}
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		seedEvictionResident(s, f, "m", "m", single, 0, now)
		s.OnRequest(reqCh("m"))
		if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.Reason != ReasonDirectSplit {
			t.Fatalf("single resident was reused under split policy: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
		}
	})
	t.Run("force cannot reuse overlapping split copy", func(t *testing.T) {
		now := placementNow
		model := placementModel(single)
		model.Request.Split = append([]int64(nil), split...)
		model.Policy = PlacementPolicy{Mode: "split", GPUs: []string{"gpu-0", "gpu-1"}}
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		vector := append([]int64(nil), split...)
		f.setState("m", process.StateReady)
		s.placement.residents["m"] = &placementResident{key: "m", logicalID: "m", signature: placementSignature(), vector: vector, state: InstanceReady}
		s.placement.logicalByPhysical["m"] = "m"
		s.OnRequest(reqChWithPlacement("m", "force", "gpu-0"))
		if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.Reason != ReasonDirectSingle || f.starts[0].plan.GPUs[0] != "gpu-0" {
			t.Fatalf("split resident was reused under force policy: stops=%+v starts=%+v grants=%+v", f.stops, f.starts, f.grants)
		}
	})
}

func TestFIFO_PlacementOpposingForceRequestsAreServedInOrder(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	s.OnRequest(reqCh("m"))
	finishTransitionLoad(t, s, f, 0)
	first := reqChWithPlacement("m", "force", "gpu-1")
	second := reqChWithPlacement("m", "force", "gpu-0")
	s.OnRequest(first)
	s.OnRequest(second)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.starts) != 2 || f.starts[1].plan.GPUs[0] != "gpu-1" || len(s.queued) != 1 {
		t.Fatalf("first force request did not win the queue: starts=%+v queued=%d", f.starts, len(s.queued))
	}
	finishTransitionLoad(t, s, f, 1)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.starts) != 3 || f.starts[2].plan.GPUs[0] != "gpu-0" {
		t.Fatalf("second force request did not follow the first: starts=%+v", f.starts)
	}
	finishTransitionLoad(t, s, f, 2)
	if f.served("m") != 3 {
		t.Fatalf("served = %d, want initial request and both transitions", f.served("m"))
	}
}

func TestFIFO_PlacementReassignedQueuedForceUsesTransition(t *testing.T) {
	now := placementNow
	model := placementModel(10 * placementGiB)
	s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
	s.limits["m"] = 1
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	queued := reqCh("m")
	queued.RequestID, queued.Revision = "queued-force", 1
	s.queued = append(s.queued, queued)
	s.placement.manualRequests[queued.RequestID] = ManualRequestStatus{ID: queued.RequestID, Revision: 1, Model: "m", State: "pending"}
	s.inFlight["m"] = 1
	s.reserved["m"] = 2 // the active request plus the queued request
	status, err := s.ReassignPlacementRequest(queued.RequestID, 1, "m", "force", []string{"gpu-1"})
	if err != nil || status.Revision != 2 || len(f.stops) != 0 {
		t.Fatalf("reassignment failed or interrupted active request: status=%+v err=%v stops=%+v", status, err, f.stops)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.stops) != 1 || len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("reassigned request did not relocate after active work: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

func TestFIFO_PlacementTransitionRespectsProtectedOtherModelAndOperatorMove(t *testing.T) {
	t.Run("protected other model", func(t *testing.T) {
		now := placementNow
		m := placementModel(10 * placementGiB)
		other := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": m, "other": other}, &now)
		seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
		seedEvictionResident(s, f, "other", "other", 18*placementGiB, 1, now)
		s.placement.residents["other"].protected = true
		s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
		if len(f.stops) != 0 || len(f.starts) != 0 || f.errored("m") != 1 || s.placement.residents["m"] == nil {
			t.Fatalf("protected foreign model was disturbed or source was lost: stops=%+v starts=%+v grants=%+v residents=%+v", f.stops, f.starts, f.grants, s.placement.residents)
		}
	})
	t.Run("operator move", func(t *testing.T) {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
		s.placement.moves["m"] = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-0"}}
		s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
		if len(f.stops) != 0 || len(f.starts) != 0 || len(s.queued) != 1 {
			t.Fatalf("automatic transition interfered with operator move: stops=%+v starts=%+v queue=%d", f.stops, f.starts, len(s.queued))
		}
	})
}

func TestRestrictSnapshotToGPUsZeroCapacityKeepsPlannerInputValid(t *testing.T) {
	snapshot := Snapshot{GPUs: []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB},
		{UUID: "gpu-1", Rank: 1},
	}}
	restrictSnapshotToGPUs(snapshot, []string{"gpu-0"})
	if snapshot.GPUs[1].Capacity != 1 {
		t.Fatalf("outside target capacity = %d, want 1 byte", snapshot.GPUs[1].Capacity)
	}
	decision := (PhysicalPlanner{}).Plan(placementNow, snapshot, Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB})
	if decision.Action != ActionLoad || decision.Reason != ReasonDirectSingle || len(decision.GPUs) != 1 || decision.GPUs[0] != "gpu-0" {
		t.Fatalf("planner rejected the synthetic zero-capacity GPU: %+v", decision)
	}
}

func TestFIFO_PlacementOverrideDeterministicFuzzServesEveryViableRequest(t *testing.T) {
	const seed int64 = 20261220
	rng := rand.New(rand.NewSource(seed))
	for trial := 0; trial < 8; trial++ {
		now := placementNow
		model := placementModel(10 * placementGiB)
		s, f := transitionFIFO(t, map[string]PlacementModel{"m": model}, &now)
		for i := 0; i < 32; i++ {
			req := reqChWithPlacement("m", "force", fmt.Sprintf("gpu-%d", rng.Intn(2)))
			req.RequestID = fmt.Sprintf("override-%d-%d", trial, i)
			switch rng.Intn(3) {
			case 1:
				req.ContextTokens = 4096
			case 2:
				req.ContextTokens = 8192
			}
			s.OnRequest(req)
			settled := false
			for step := 0; step < 100; step++ {
				active := make([]string, 0, len(s.active))
				for key := range s.active {
					active = append(active, key)
				}
				sort.Strings(active)
				if len(active) > 0 {
					key := active[0]
					swap := s.active[key]
					f.setState(key, process.StateReady)
					s.OnSwapDone(SwapDone{ModelID: key, Generation: swap.generation})
					continue
				}
				inflight := make([]string, 0, len(s.inFlight))
				for key, count := range s.inFlight {
					if count > 0 {
						inflight = append(inflight, key)
					}
				}
				sort.Strings(inflight)
				if len(inflight) > 0 {
					s.OnServeDone(ServeDoneEvent{ModelID: inflight[0]})
					continue
				}
				s.drainQueuePlacement()
				if len(s.queued) == 0 && len(s.active) == 0 {
					settled = true
					break
				}
			}
			if !settled {
				t.Fatalf("seed=%d trial=%d request=%d did not settle: queued=%d active=%v transitions=%v", seed, trial, i, len(s.queued), s.active, s.placement.contextTransitions)
			}
			grants := 0
			for _, grant := range f.grants {
				if grant.req.Respond != req.Respond {
					continue
				}
				grants++
				if grant.err != nil || !grant.serve {
					t.Fatalf("seed=%d trial=%d request=%d was not served: %+v", seed, trial, i, grant)
				}
			}
			if grants != 1 {
				t.Fatalf("seed=%d trial=%d request=%d grants=%d, want exactly one", seed, trial, i, grants)
			}
		}
	}
}
