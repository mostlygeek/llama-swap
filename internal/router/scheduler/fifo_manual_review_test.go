package scheduler

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

func setPolicy(s *FIFO, mode string, g ...string) {
	m := s.placement.cfg.Models["m"]
	m.Policy = PlacementPolicy{Mode: mode, GPUs: g}
	s.placement.cfg.Models["m"] = m
}
func idReq(model, id string) HandlerReq {
	r := reqCh(model)
	r.RequestID = id
	r.Revision = 1
	return r
}

// prefer must beat a lower load on the other GPU
func TestPlacement_Manual_Review_PreferBeatsLoad(t *testing.T) {
	s, f, c := elasticFixture(t, 2, 1, 0)
	f.gpus[0].Utilization = Utilization{Valid: true, Percent: 1, SampledAt: *c}
	f.gpus[1].Utilization = Utilization{Valid: true, Percent: 60, SampledAt: *c}
	setPolicy(s, "prefer", "gpu-1")
	s.OnRequest(reqCh("m"))
	if g := f.starts[0].plan.GPUs[0]; g != "gpu-1" {
		t.Fatalf("prefer ignored: %s", g)
	}
}

// force gpu-1 must not ride a load on gpu-0
func TestPlacement_Manual_Review_ForceJoinsForeignLoad(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 4, 0)
	s.OnRequest(reqCh("m"))
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if n := len(s.active["m"].waiters); n != 1 {
		t.Fatalf("forced gpu-1 request joined load on %v (%d waiters)", f.starts[0].plan.GPUs, n)
	}
}

// force policy must not fan out a replica elsewhere
func TestPlacement_Manual_Review_FanoutIgnoresForce(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	setPolicy(s, "force", "gpu-0")
	for i := 0; i < 3; i++ {
		s.OnRequest(reqCh("m"))
	}
	completeReplicaLoad(t, s, f, "m")
	if len(f.starts) != 1 {
		t.Fatalf("replica started on %v despite force gpu-0", f.starts[1].plan.GPUs)
	}
}

// idle split resident of another model is evictable for a forced GPU
func TestPlacement_Manual_Review_ForceEvictsIdleSplit(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	s.placement.cfg.Models["big"] = PlacementModel{Request: Request{LogicalID: "big", Signature: placementSignature(), Split: []int64{18 * placementGiB, 18 * placementGiB}}}
	s.placement.logicalByPhysical["big"] = "big"
	s.placement.residents["big"] = &placementResident{key: "big", logicalID: "big", signature: placementSignature(), vector: []int64{18 * placementGiB, 18 * placementGiB}, state: InstanceReady, lastActive: placementNow}
	f.setState("big", process.StateReady)
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.starts) != 1 {
		t.Fatalf("starts=%d errors=%d queued=%d", len(f.starts), f.errored(""), len(s.queued))
	}
}

// rejected and failed requests must not stay pending in the API
func TestPlacement_Manual_Review_StatusLeak(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	r := idReq("m", "rej")
	r.PlacementMode, r.GPUUUIDs = "force", []string{"nope"}
	s.OnRequest(r)
	s.OnRequest(idReq("m", "fail"))
	for i := 0; i < 3 && len(s.active) > 0; i++ {
		f.setState("m", process.StateStopped)
		s.OnSwapDone(f.done("m", errors.New("boom")))
	}
	for id, st := range s.placement.manualRequests {
		if st.State == "pending" {
			t.Errorf("%s stuck pending (queued=%d active=%d)", id, len(s.queued), len(s.active))
		}
	}
}

func loadOther(t *testing.T, s *FIFO, f *fakePlacementEffects) {
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("other"))
	completeReplicaLoad(t, s, f, "other")
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
}

// a move waiting for an active model must resume when it finishes
func TestPlacement_Manual_Review_MoveResumes(t *testing.T) {
	s, f, c := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	loadOther(t, s, f)
	if err := s.ApplyPlacementMove("m", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "other"})
	*c = c.Add(5 * time.Second)
	s.OnPlacementTimer()
	if len(f.starts) != 3 {
		t.Fatalf("move stuck: moves=%v residents=%d starts=%d", s.placement.moves, len(s.placement.residents), len(f.starts))
	}
}

// an impossible move must be refused without unloading the model
func TestPlacement_Manual_Review_ImpossibleMove(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	loadOther(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "other"})
	s.placement.residents["other"].protected = true
	err := s.ApplyPlacementMove("m", []string{"gpu-1"})
	if err == nil || s.placement.residents["m"] == nil {
		t.Fatalf("err=%v stops=%v moves=%v", err, f.stops, s.placement.moves)
	}
}

// a move requested during the first load must survive that load's completion
func TestPlacement_Manual_Review_MoveDuringLoad(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	s.OnRequest(reqCh("m"))
	if err := s.ApplyPlacementMove("m", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	completeReplicaLoad(t, s, f, "m")
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.starts) != 2 || f.starts[1].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("move lost: starts=%d moves=%v", len(f.starts), s.placement.moves)
	}
}

// move must not turn prefer into force
func TestPlacement_Manual_Review_MoveKeepsPolicy(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	setPolicy(s, "prefer", "gpu-1")
	_ = s.ApplyPlacementMove("m", []string{"gpu-1"})
	if p := s.placement.cfg.Models["m"].Policy.Mode; p != "prefer" {
		t.Fatalf("policy became %s", p)
	}
}

// force on a GPU too small must be rejected, with no eviction
func TestPlacement_Manual_Review_ForceImpossible(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.gpus[1].Capacity = 8 * placementGiB
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if f.errored("") != 1 || len(f.starts) != 0 {
		t.Fatalf("errors=%d queued=%d", f.errored(""), len(s.queued))
	}
}

// same-model request during a REAL replica drain goes to the primary or queues
func TestPlacement_Manual_Review_SameModelDuringRealDrain(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	s.OnRequest(reqCh("other"))
	if !s.placement.residents[ReplicaKey("m")].draining {
		t.Fatal("setup")
	}
	s.OnRequest(reqCh("m"))
	if f.errored("") != 0 {
		t.Fatalf("rejected: %v", f.grants[len(f.grants)-1].err)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	// An older queued model retains FIFO priority and can require m to reload;
	// the probe's original immediate-grant assertion ran before that load's
	// SwapDone and confused a valid pending waiter with a lost request.
	if f.errored("") != 0 || f.served(ReplicaKey("m")) != 1 || (f.served("m") != 2 && s.active["m"] == nil && len(s.queued) == 0) {
		t.Fatalf("request lost or assigned to draining replica: served=%d queued=%d active=%v", f.served("m"), len(s.queued), s.active)
	}
}

// force policy with several coalesced waiters must not fan out elsewhere
func TestPlacement_Manual_Review_FanoutIgnoresForce2(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 2, 1)
	setPolicy(s, "force", "gpu-0")
	s.OnRequest(reqCh("m"))
	s.OnRequest(reqCh("m"))
	s.limits["m"] = 1
	completeReplicaLoad(t, s, f, "m")
	if len(f.starts) != 1 {
		t.Fatalf("replica on %v despite force gpu-0", f.starts[1].plan.GPUs)
	}
}

func TestPlacement_Manual_Review_ForceWaitsForActiveSplitVictim(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	big := PlacementModel{Request: Request{LogicalID: "big", Signature: placementSignature(), Split: []int64{18 * placementGiB, 18 * placementGiB}}}
	s.placement.cfg.Models["big"] = big
	s.placement.logicalByPhysical["big"] = "big"
	s.placement.residents["big"] = &placementResident{key: "big", logicalID: "big", signature: big.Request.Signature, vector: append([]int64(nil), big.Request.Split...), state: InstanceReady, lastActive: placementNow}
	s.inFlight["big"] = 1
	f.setState("big", process.StateReady)
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if f.errored("") != 0 || len(s.queued) != 1 || len(f.starts) != 0 {
		t.Fatalf("active split victim was rejected, stopped or bypassed: errors=%d queue=%d starts=%v", f.errored(""), len(s.queued), f.starts)
	}
}

func TestPlacement_Manual_Review_CancelMove(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	f.gpus[1].External = 14 * placementGiB
	stops := len(f.stops)
	if err := s.ApplyPlacementMove("m", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	if len(f.stops) != stops || s.placement.residents["m"].draining {
		t.Fatal("move drained the source before its target plan became viable")
	}
	if err := s.CancelPlacementMove("m"); err != nil {
		t.Fatal(err)
	}
	if len(s.placement.moves) != 0 || len(f.stops) != stops || s.placement.residents["m"].draining {
		t.Fatalf("pending move was not cancelled safely: moves=%v stops=%v", s.placement.moves, f.stops)
	}
}

func TestPlacement_Manual_Review_RequestHistoryKeepsLast50Terminal(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	for i := 0; i < 60; i++ {
		id := fmt.Sprintf("history-%02d", i)
		s.OnRequest(idReq("m", id))
		if s.active["m"] != nil {
			completeReplicaLoad(t, s, f, "m")
		}
		s.OnServeDone(ServeDoneEvent{ModelID: "m", RequestID: id})
	}
	status, err := s.PlacementStatus()
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Requests) != 50 || status.Requests[0].ID != "history-10" || status.Requests[len(status.Requests)-1].ID != "history-59" {
		t.Fatalf("terminal request history = %d (%v..%v), want latest 50", len(status.Requests), status.Requests[0].ID, status.Requests[len(status.Requests)-1].ID)
	}
}

func TestPlacement_Manual_Review_ReassignCannotChangeModel(t *testing.T) {
	s, _, _ := elasticFixture(t, 2, 1, 0)
	for i := range s.placement.cfg.GPUs() {
		s.placement.cfg.GPUs()[i].External = 20 * placementGiB
	}
	req := idReq("m", "fixed-model")
	s.OnRequest(req)
	if _, err := s.ReassignPlacementRequest(req.RequestID, 1, "other", "", nil); !errors.Is(err, ErrPlacementReassignModel) {
		t.Fatalf("cross-model reassignment error = %v", err)
	}
}

func TestPlacement_Manual_Review_CancelKeepsReassignedRevision(t *testing.T) {
	s, _, _ := elasticFixture(t, 2, 1, 0)
	s.placement.cfg.GPUs()[0].External = 20 * placementGiB
	s.placement.cfg.GPUs()[1].External = 20 * placementGiB
	req := idReq("m", "revision-cancel")
	s.OnRequest(req)
	if _, err := s.ReassignPlacementRequest(req.RequestID, 1, "m", "force", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	s.OnCancel(req)
	status := s.placement.manualRequests[req.RequestID]
	if status.Revision != 2 || status.State != "cancelled" {
		t.Fatalf("cancel regressed request revision/state: %+v", status)
	}
}
