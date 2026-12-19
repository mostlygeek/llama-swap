package scheduler

import (
	"errors"
	"fmt"
	"math/rand"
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

// Reconcile the stale replica drain before planning the later same-model request.
func TestPlacement_Manual_Review_SameModelDuringRealDrain(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	other := reqCh("other")
	s.OnRequest(other)
	if !s.placement.residents[ReplicaKey("m")].draining {
		t.Fatal("setup")
	}
	mRequest := reqCh("m")
	s.OnRequest(mRequest)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.starts) != 3 || f.starts[2].model != "other" {
		t.Fatalf("older competing model did not take priority: starts=%+v", f.starts)
	}
	if len(s.queued) != 1 || s.queued[0].Respond != mRequest.Respond || s.placement.residents[ReplicaKey("m")] == nil {
		t.Fatalf("same-model request did not wait for the surviving replica: queue=%+v active=%v residents=%+v", s.queued, s.active, s.placement.residents)
	}
	if s.placement.residents[ReplicaKey("m")].draining {
		t.Fatal("replica remained DRAINING after its competing demand left the queue")
	}
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	if g := lastGrant(t, f); g.req.Respond != mRequest.Respond || g.model != ReplicaKey("m") {
		t.Fatalf("queued request did not use the surviving replica: %+v", g)
	}
}

func TestPlacement_Manual_Review_DrainingReplicaCannotBeDuplicatedOnItsGPU(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	f.setState("m", process.StateStopped)
	s.reconcileResidents(*clock)

	other := s.placement.cfg.Models["other"]
	other.Request.Single = 15 * placementGiB
	s.placement.cfg.Models["other"] = other
	s.placement.residents["other"] = &placementResident{
		key: "other", logicalID: "other", signature: other.Request.Signature,
		vector: []int64{15 * placementGiB, 0}, state: InstanceReady,
	}
	s.placement.logicalByPhysical["other"] = "other"
	f.setState("other", process.StateReady)
	replica := s.placement.residents[ReplicaKey("m")]
	replica.draining, replica.drainFor = true, "other"
	starts := len(f.starts)
	req := reqCh("m")
	s.OnRequest(req)
	if len(f.starts) != starts || len(s.queued) != 1 || s.queued[0].Respond != req.Respond {
		t.Fatalf("started a second copy on a nonempty GPU instead of waiting: starts=%+v queue=%+v", f.starts, s.queued)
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

func TestPlacement_Manual_StatusIncludesModelPolicies(t *testing.T) {
	s, _, _ := elasticFixture(t, 3, 1, 0)
	setPolicy(s, "split", "gpu-0", "gpu-2")
	m := s.placement.cfg.Models["m"]
	m.Request.Split = []int64{5 * placementGiB, 0, 5 * placementGiB}
	s.placement.cfg.Models["m"] = m
	status, err := s.PlacementStatus()
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Models) != 3 || status.Models[0].Model != "m" || status.Models[0].Mode != "split" ||
		!equalStrings(status.Models[0].GPUs, []string{"gpu-0", "gpu-2"}) ||
		!equalStrings(status.Models[0].SplitGPUs, []string{"gpu-0", "gpu-2"}) {
		t.Fatalf("model placement policy missing from status: %+v", status.Models)
	}
}

func TestPlacement_Manual_Review_DeterministicEventFuzz(t *testing.T) {
	const seed int64 = 20261219
	rng := rand.New(rand.NewSource(seed))
	for trial := 0; trial < 16; trial++ {
		gpuCount := 2 + rng.Intn(2)
		s, f, _ := elasticFixture(t, gpuCount, 1+rng.Intn(2), 1)
		f.stopConfirms = true
		if rng.Intn(2) == 0 {
			split := make([]int64, gpuCount)
			split[0], split[1] = 15*placementGiB, 15*placementGiB
			other := s.placement.cfg.Models["other"]
			other.Request.Single, other.Request.Split = 0, split
			s.placement.cfg.Models["other"] = other
		}
		m := s.placement.cfg.Models["m"]
		m.ReplicaMinSavings = 0
		s.placement.cfg.Models["m"] = m
		requests := make([]HandlerReq, 0, 100)
		step := 0
		f.onStop = func(ids []string) {
			for _, id := range ids {
				if s.inFlight[id] != 0 {
					t.Errorf("seed=%d trial=%d step=%d stopped %s with %d active inferences", seed, trial, step, id, s.inFlight[id])
				}
			}
		}
		check := func() {
			t.Helper()
			snapshot, ok := s.placementSnapshot()
			if !ok {
				t.Fatalf("seed=%d trial=%d step=%d: invalid GPU snapshot", seed, trial, step)
			}
			_, available := placementResources(snapshot)
			for i, bytes := range available {
				if bytes < 0 {
					t.Fatalf("seed=%d trial=%d step=%d: GPU %s over budget by %d", seed, trial, step, snapshot.GPUs[i].UUID, -bytes)
				}
			}
			byLogical := map[string][]Instance{}
			for _, instance := range snapshot.Instances {
				byLogical[instance.LogicalID] = append(byLogical[instance.LogicalID], instance)
			}
			for logical, copies := range byLogical {
				if limit := s.replicaCopies(logical); len(copies) > limit {
					t.Fatalf("seed=%d trial=%d step=%d: %s has %d copies, limit %d", seed, trial, step, logical, len(copies), limit)
				}
				for i := 0; i < len(copies); i++ {
					for j := i + 1; j < len(copies); j++ {
						for gpu, bytes := range copies[i].Vector {
							if bytes > 0 && copies[j].Vector[gpu] > 0 {
								t.Fatalf("seed=%d trial=%d step=%d: %s copies %s and %s overlap on %s", seed, trial, step, logical, copies[i].Key, copies[j].Key, snapshot.GPUs[gpu].UUID)
							}
						}
					}
				}
			}
		}
		models := []string{"m", "other", "small"}
		for step = 0; step < 80; step++ {
			switch rng.Intn(10) {
			case 0, 1:
				model := models[rng.Intn(len(models))]
				req := idReq(model, fmt.Sprintf("seed-%d-trial-%d-req-%d", seed, trial, step))
				requests = append(requests, req)
				s.OnRequest(req)
			case 2:
				physical := []string{"m", ReplicaKey("m"), "other", "small"}[rng.Intn(4)]
				if sw := s.active[physical]; sw != nil {
					f.setState(physical, process.StateReady)
					s.OnSwapDone(f.done(physical, nil))
				}
			case 3:
				physical := []string{"m", ReplicaKey("m"), "other", "small"}[rng.Intn(4)]
				if sw := s.active[physical]; sw != nil {
					f.setState(physical, process.StateStopped)
					s.OnSwapDone(f.done(physical, errors.New("seeded load failure")))
				}
			case 4:
				keys := make([]string, 0, len(s.inFlight))
				for key, active := range s.inFlight {
					if active > 0 {
						keys = append(keys, key)
					}
				}
				if len(keys) > 0 {
					key := keys[rng.Intn(len(keys))]
					s.OnServeDone(ServeDoneEvent{ModelID: key})
				}
			case 5:
				if len(requests) > 0 {
					s.OnCancel(requests[rng.Intn(len(requests))])
				}
			case 6:
				target := fmt.Sprintf("gpu-%d", rng.Intn(gpuCount))
				if s.ApplyPlacementMove("m", []string{target}) == nil && rng.Intn(2) == 0 {
					_ = s.CancelPlacementMove("m")
				}
			case 7:
				req := idReq("m", fmt.Sprintf("seed-%d-trial-%d-override-%d", seed, trial, step))
				req.PlacementMode = "force"
				req.GPUUUIDs = []string{fmt.Sprintf("gpu-%d", rng.Intn(gpuCount))}
				requests = append(requests, req)
				s.OnRequest(req)
			case 8:
				req := idReq("m", fmt.Sprintf("seed-%d-trial-%d-context-%d", seed, trial, step))
				if rng.Intn(2) == 0 {
					req.ContextTokens = 4096
				} else {
					req.ContextTokens = 8192
				}
				requests = append(requests, req)
				s.OnRequest(req)
			case 9:
				if len(requests) > 0 {
					req := requests[rng.Intn(len(requests))]
					if req.RequestID != "" {
						_, _ = s.ReassignPlacementRequest(req.RequestID, req.Revision, req.Model, "prefer", []string{fmt.Sprintf("gpu-%d", rng.Intn(gpuCount))})
					}
				}
			}
			check()
		}

		f.stopConfirms = true
		for step = 80; step < 160; step++ {
			for _, req := range requests {
				s.OnCancel(req)
			}
			for model := range s.placement.moves {
				_ = s.CancelPlacementMove(model)
			}
			for key, active := range s.inFlight {
				for active > 0 {
					s.OnServeDone(ServeDoneEvent{ModelID: key})
					active = s.inFlight[key]
				}
			}
			keys := make([]string, 0, len(s.active))
			for key := range s.active {
				keys = append(keys, key)
			}
			for _, key := range keys {
				if s.active[key] != nil {
					f.setState(key, process.StateReady)
					s.OnSwapDone(f.done(key, nil))
				}
			}
			s.drainQueuePlacement()
			check()
			if len(s.queued) == 0 && len(s.active) == 0 && len(s.placement.deadlines) == 0 && len(s.placement.moves) == 0 && s.placement.claim == nil {
				break
			}
		}
		if len(s.queued) != 0 || len(s.active) != 0 || len(s.placement.deadlines) != 0 || len(s.placement.moves) != 0 || s.placement.claim != nil {
			t.Fatalf("seed=%d trial=%d: work did not quiesce: queued=%d active=%d deadlines=%d moves=%d claim=%v", seed, trial, len(s.queued), len(s.active), len(s.placement.deadlines), len(s.placement.moves), s.placement.claim)
		}
		for key, active := range s.inFlight {
			if active != 0 {
				t.Fatalf("seed=%d trial=%d: %s retained %d active inferences", seed, trial, key, active)
			}
		}
		for model, reserved := range s.reserved {
			if reserved != 0 {
				t.Fatalf("seed=%d trial=%d: %s retained %d request reservations", seed, trial, model, reserved)
			}
		}
		for _, swap := range s.active {
			if len(swap.waiters) != 0 {
				t.Fatalf("seed=%d trial=%d: active swap retained %d waiters", seed, trial, len(swap.waiters))
			}
		}
	}
}

func TestPlacement_Manual_MoveRequiresExactSplitGPUSet(t *testing.T) {
	f := newFakePlacementEffects(placementFreshGPUs(placementNow))
	now := placementNow
	model := placementSplitModel([]int64{8 * placementGiB, 8 * placementGiB, 0})
	f.gpus = append(f.gpus, GPU{UUID: "gpu-2", Capacity: 24 * placementGiB, Margin: placementGiB})
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"big": model}), f)
	if _, err := s.PreviewPlacementMove("big", []string{"gpu-0", "gpu-1", "gpu-2"}); err == nil {
		t.Fatal("preview accepted extra GPU outside split vector")
	}
	if err := s.ApplyPlacementMove("big", []string{"gpu-0", "gpu-1", "gpu-2"}); err == nil {
		t.Fatal("apply accepted extra GPU outside split vector")
	}
}

func TestPlacement_UnloadCancelsOnlyTargetPendingMove(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(10 * placementGiB), "other": placementModel(10 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 0, now)
	s.placement.moves["m"] = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-1"}}
	s.placement.moves["other"] = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-0"}}
	s.placement.residents["m"].draining, s.placement.residents["m"].drainFor = true, "m"
	s.OnUnload([]string{"m"}, time.Second)
	if _, ok := s.placement.moves["m"]; ok {
		t.Fatal("unload retained target move")
	}
	if _, ok := s.placement.moves["other"]; !ok {
		t.Fatal("unload removed unrelated move")
	}
	if r := s.placement.residents["m"]; r != nil {
		t.Fatalf("unload retained target resident: %+v", r)
	}
}
