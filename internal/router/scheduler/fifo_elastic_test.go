package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

var errElasticStart = errors.New("replica startup failed")

func elasticFixture(t *testing.T, gpuCount, limit, threshold int) (*FIFO, *fakePlacementEffects, *time.Time) {
	t.Helper()
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, gpuCount))
	m := replicaModel(10*placementGiB, 2)
	m.ReplicaQueueThreshold = threshold
	s, clock := newReplicaFIFO(t, f, map[string]PlacementModel{
		"m": m, "other": placementModel(15 * placementGiB), "small": placementModel(5 * placementGiB),
	}, nil, limit)
	s.placement.cfg.MaxQueuedRequestsPerModel = 3
	// newReplicaFIFO enables the experimental threshold for historical tests;
	// each R case sets the policy explicitly here.
	m = s.placement.cfg.Models["m"]
	m.ReplicaQueueThreshold = threshold
	s.placement.cfg.Models["m"] = m
	return s, f, clock
}

func elasticLoadPair(t *testing.T, s *FIFO, f *fakePlacementEffects) {
	t.Helper()
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if _, ok := s.active[ReplicaKey("m")]; !ok {
		t.Fatal("replica did not start")
	}
	completeReplicaLoad(t, s, f, ReplicaKey("m"))
}

func TestFIFO_Elastic_R01(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.placement.cfg.MaxQueuedRequestsPerModel = 3
	m := s.placement.cfg.Models["m"]
	m.MaxReplicas = 1
	s.placement.cfg.Models["m"] = m
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || len(s.queued) != 1 {
		t.Fatalf("base mode replicated: starts=%d queued=%d", len(f.starts), len(s.queued))
	}
}

func TestFIFO_Elastic_R02(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 2, 1)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || f.served("m") != 2 {
		t.Fatalf("did not reuse primary slot: starts=%d served=%d", len(f.starts), f.served("m"))
	}
}

func TestFIFO_Elastic_R03(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 2 || f.starts[1].model != ReplicaKey("m") {
		t.Fatalf("eligible elastic request did not reserve replica: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R04(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || len(s.queued) != 1 {
		t.Fatalf("replica started without timing samples or experimental threshold: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R05(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.gpus[0].Active = true
	s.OnRequest(reqCh("other"))
	f.gpus[0].Active = false
	completeReplicaLoad(t, s, f, "other")
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 2 || f.starts[1].model != "m" {
		t.Fatalf("occupied GPU used for replica: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R06(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.gpus[0].Active = true
	s.OnRequest(reqCh("other"))
	f.gpus[0].Active = false
	completeReplicaLoad(t, s, f, "other")
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	if _, exists := s.active[ReplicaKey("m")]; exists {
		t.Fatal("loading resident on GPU1 was ignored as a committed reservation")
	}
}

func TestFIFO_Elastic_R07(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	a, b := reqCh("m"), reqCh("m")
	s.OnRequest(a)
	s.OnRequest(b)
	if len(f.starts) != 2 || s.active[ReplicaKey("m")] == nil || len(s.active[ReplicaKey("m")].waiters) != 1 {
		t.Fatalf("concurrent callers started duplicate replicas: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R08(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	s.OnRequest(reqCh("m"))
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || len(s.active["m"].waiters) != 1 || len(s.queued) != 1 {
		t.Fatalf("cold calls did not share initial load: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R09(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	r := reqCh("m")
	s.OnRequest(r)
	if lastGrant(t, f).model != ReplicaKey("m") {
		t.Fatalf("idle replica not selected while primary is busy: %+v", lastGrant(t, f))
	}
	if len(f.starts) != 2 {
		t.Fatalf("third copy started: %+v", f.starts)
	}
}

func TestFIFO_Elastic_R10(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	before := len(f.starts)
	s.OnRequest(reqCh("other"))
	if len(f.stops) == 0 || f.stops[len(f.stops)-1].ids[0] != ReplicaKey("m") {
		t.Fatalf("idle replica was not recovered first: %+v", f.stops)
	}
	if f.states[ReplicaKey("m")] != process.StateStopped {
		t.Fatal("replica stop was not confirmed")
	}
	if len(f.starts) != before+1 || f.starts[before].model != "other" {
		t.Fatalf("target did not start exactly once after confirmed stop: %+v", f.starts[before:])
	}
}

func TestFIFO_Elastic_R11(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = false
	elasticLoadPair(t, s, f)
	s.OnRequest(reqCh("other"))
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || !r.draining {
		t.Fatal("active replica was not marked DRAINING")
	}
	s.OnRequest(reqCh("other"))
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || !r.draining {
		t.Fatal("live demand did not re-establish DRAINING")
	}
	if f.states[ReplicaKey("m")] == process.StateStopped {
		t.Fatal("active inference was interrupted")
	}
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	before := len(f.starts)
	if f.states[ReplicaKey("m")] != process.StateReady || len(f.starts) != before {
		t.Fatal("unconfirmed stop freed VRAM or started target")
	}
	f.stopConfirms = true
	*clock = clock.Add(2 * time.Second)
	s.OnPlacementTimer()
	if f.states[ReplicaKey("m")] != process.StateStopped || len(f.starts) != before+1 || f.starts[before].model != "other" {
		t.Fatalf("retry did not confirm stop then start exactly once: starts=%+v state=%v stops=%+v resident=%+v queue=%d", f.starts[before:], f.states[ReplicaKey("m")], f.stops, s.placement.residents[ReplicaKey("m")], len(s.queued))
	}
}

func TestFIFO_Elastic_R11CancellationClearsDrain(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	ctx, cancel := context.WithCancel(context.Background())
	pending := reqChWithCtx("other", ctx)
	s.OnRequest(pending)
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || !r.draining {
		t.Fatal("competing demand did not mark replica draining")
	}
	cancel()
	s.OnCancel(pending)
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || r.draining {
		t.Fatal("cancelling the competing demand did not clear DRAINING")
	}
}

func TestFIFO_Elastic_R12(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	r := s.placement.residents[ReplicaKey("m")]
	r.draining = true
	r.drainFor = "other"
	request := reqCh("m")
	s.OnRequest(request)
	if g := lastGrant(t, f); g.req.Respond != request.Respond || g.model != "m" {
		t.Fatalf("request entered draining replica or failed to use primary: %+v", g)
	}
}

func TestFIFO_Elastic_R13(t *testing.T) {
	s, f, _ := elasticFixture(t, 3, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnRequest(reqCh("small"))
	if len(f.stops) != 0 || len(f.starts) != 3 || f.starts[2].model != "small" {
		t.Fatalf("freestanding direct placement caused replica drain: starts=%+v stops=%+v", f.starts, f.stops)
	}
}

func TestFIFO_Elastic_R14(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	// A large split-style demand remains a claim while a replica serves; it may
	// never force an active inference to stop.
	otherRequest := placementModel(15 * placementGiB).Request
	otherRequest.LogicalID = "other"
	otherRequest.Split = []int64{15 * placementGiB, 15 * placementGiB}
	s.placement.cfg.Models["other"] = PlacementModel{Request: otherRequest}
	s.OnRequest(reqCh("other"))
	if s.placement.claim == nil {
		t.Fatal("large blocked demand did not retain its progressive claim")
	}
	if f.states[ReplicaKey("m")] != process.StateReady {
		t.Fatal("large demand interrupted an active replica")
	}
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || !r.draining {
		t.Fatal("large claim did not reserve replica recovery as the first drain step")
	}
	before := len(f.starts)
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	if f.states[ReplicaKey("m")] != process.StateStopped {
		t.Fatal("large claim did not confirm replica stop")
	}
	if len(f.starts) != before+1 || f.starts[before].model != "other" {
		t.Fatalf("large target did not start exactly once after confirmed recovery: %+v", f.starts[before:])
	}
}

func TestFIFO_Elastic_R15(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	w := reqCh("m")
	s.OnRequest(w)
	replica := ReplicaKey("m")
	done := f.done(replica, nil)
	f.setState(replica, process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: replica, Generation: done.Generation, Err: errElasticStart})
	if f.errored("") != 0 || s.placement.residents["m"] == nil {
		t.Fatal("replica failure damaged primary or failed caller")
	}
}

func TestFIFO_Elastic_R16(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	f.stopConfirms = true
	m := s.placement.cfg.Models["m"]
	m.ReplicaTTL = time.Second
	s.placement.cfg.Models["m"] = m
	*clock = clock.Add(2 * time.Second)
	s.OnPlacementTimer()
	if f.states[ReplicaKey("m")] != process.StateReady {
		t.Fatal("TTL interrupted active inference")
	}
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	*clock = clock.Add(2 * time.Second)
	s.OnPlacementTimer()
	if f.states[ReplicaKey("m")] != process.StateStopped {
		t.Fatal("idle replica did not expire after TTL")
	}
}

func TestFIFO_Elastic_R17(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.placement.cfg.Models["other"] = placementModel(100 * placementGiB)
	s.OnRequest(reqCh("other"))
	if r := s.placement.residents[ReplicaKey("m")]; r == nil || r.draining {
		t.Fatal("impossible request drained a replica")
	}
}

func TestFIFO_Elastic_R18(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	f.setState("m", process.StateStopped)
	r := reqCh("m")
	s.OnRequest(r)
	if g := lastGrant(t, f); g.req.Respond != r.Respond || g.model != ReplicaKey("m") {
		t.Fatalf("sole surviving replica was not promoted for routing: %+v", g)
	}
}

func TestFIFO_Elastic_DrainingLoadKeepsReservation(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 2, 1)
	s.OnRequest(reqCh("m"))
	f.setState("m", process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation})
	s.OnRequest(reqCh("m"))
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 2 || s.active[ReplicaKey("m")] == nil {
		t.Fatalf("setup did not create an in-flight replica: %+v", f.starts)
	}
	f.stopConfirms = true
	s.OnRequest(reqCh("other"))
	r := s.placement.residents[ReplicaKey("m")]
	if r == nil || !r.draining || s.active[ReplicaKey("m")] == nil {
		t.Fatalf("loading replica was removed instead of drained: resident=%+v active=%v", r, s.active)
	}
	beforeWaiters := len(s.active[ReplicaKey("m")].waiters)
	s.OnRequest(reqCh("m"))
	if got := len(s.active[ReplicaKey("m")].waiters); got != beforeWaiters {
		t.Fatalf("new request joined draining replica load: waiters %d->%d", beforeWaiters, got)
	}
	if s.placement.residents[ReplicaKey("m")] == nil {
		t.Fatal("draining allocation was forgotten before load completion")
	}
}

func TestFIFO_Elastic_SoleReplicaIsOrdinaryEvictionCandidate(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	f.setState("m", process.StateStopped)
	before := len(f.starts)
	s.OnRequest(reqCh("other"))
	if len(f.starts) != before+1 || f.starts[before].model != "other" {
		t.Fatalf("sole surviving replica prevented target placement: starts=%+v stops=%+v", f.starts[before:], f.stops)
	}
}

func TestFIFO_Elastic_ReplicaInheritsModelTTL(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	m := s.placement.cfg.Models["m"]
	m.TTL = 5 * time.Second
	m.ReplicaTTL = 0
	s.placement.cfg.Models["m"] = m
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	*clock = clock.Add(6 * time.Second)
	s.OnPlacementTimer()
	if f.states[ReplicaKey("m")] != process.StateStopped {
		t.Fatal("replica did not inherit model TTL")
	}
}

func TestPlacement_Manual_M01(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-0" {
		t.Fatalf("auto policy diverged from V4 rank: %+v", f.starts)
	}
}

func TestPlacement_Manual_M06(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	before := len(f.starts)
	impact, err := s.PreviewPlacementMove("m", []string{"gpu-1"})
	if err != nil || impact["requiresReload"] != true {
		t.Fatalf("move preview: %v %v", impact, err)
	}
	if len(f.starts) != before {
		t.Fatal("preview moved the process")
	}
	if err := s.ApplyPlacementMove("m", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	if len(f.starts) != before+1 || f.starts[before].plan.GPUs[0] != "gpu-1" {
		t.Fatalf("confirmed move did not reload on target: %+v", f.starts[before:])
	}
}

func TestPlacement_Manual_MoveQueuesNewRequests(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.stopConfirms = true
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	if err := s.ApplyPlacementMove("m", []string{"gpu-1"}); err != nil {
		t.Fatal(err)
	}
	starts := len(f.starts)
	req := reqCh("m")
	s.OnRequest(req)
	if len(f.starts) != starts || len(s.queued) != 1 {
		t.Fatalf("new request bypassed the pending move: starts=%d queued=%d", len(f.starts), len(s.queued))
	}
}

func TestPlacement_Manual_M08(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: ReplicaKey("m")})
	policy := s.placement.cfg.Models["m"].Policy
	s.OnRequest(reqChWithPlacement("m", "instance", ReplicaKey("m")))
	if lastGrant(t, f).model != ReplicaKey("m") || s.placement.cfg.Models["m"].Policy.Mode != policy.Mode {
		t.Fatalf("request override missed replica or changed policy: grants=%+v policy=%+v", f.grants, s.placement.cfg.Models["m"].Policy)
	}
}

func TestPlacement_Manual_M10(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 0)
	s.placement.cfg.QueueTimeout = time.Minute
	f.gpus[0].External, f.gpus[1].External = 20*placementGiB, 20*placementGiB
	first := reqCh("m")
	first.RequestID, first.Revision = "req-1", 1
	second := reqCh("small")
	second.RequestID, second.Revision = "req-2", 1
	s.OnRequest(first)
	s.OnRequest(second)
	deadline := s.placement.deadlines[first.Respond]
	status, err := s.ReassignPlacementRequest("req-1", 1, "m", "force", []string{"gpu-1"})
	if err != nil || status.Revision != 2 {
		t.Fatalf("reassign result %+v, %v", status, err)
	}
	if len(s.queued) != 2 || s.queued[0].RequestID != "req-1" || s.queued[1].RequestID != "req-2" {
		t.Fatalf("queue position changed: %+v", s.queued)
	}
	if s.placement.deadlines[first.Respond] != deadline || s.reserved["m"] != 1 {
		t.Fatalf("deadline/reservations not moved atomically: deadline=%+v reserved=%v", s.placement.deadlines[first.Respond], s.reserved)
	}
	*clock = clock.Add(time.Second)
}

func TestPlacement_Manual_M11(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	req := reqCh("m")
	req.RequestID, req.Revision = "req-dispatched", 1
	s.OnRequest(req)
	completeReplicaLoad(t, s, f, "m")
	if _, err := s.ReassignPlacementRequest(req.RequestID, 1, "other", "", nil); err == nil || !strings.Contains(err.Error(), "dispatched") {
		t.Fatalf("dispatched request was editable: %v", err)
	}
}

func TestPlacement_ManualReassignRejectsInvalidSplitWithoutMutation(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.gpus[0].External, f.gpus[1].External = 20*placementGiB, 20*placementGiB
	model := s.placement.cfg.Models["m"]
	model.Request.Split = nil
	s.placement.cfg.Models["m"] = model
	req := reqCh("m")
	req.RequestID, req.Revision = "req-invalid-split", 1
	s.OnRequest(req)
	if _, err := s.ReassignPlacementRequest(req.RequestID, 1, "m", "split", []string{"gpu-0", "gpu-1"}); err == nil {
		t.Fatal("split without configured vector accepted")
	}
	if len(s.queued) != 1 || s.queued[0].RequestID != req.RequestID || s.queued[0].PlacementMode != "" {
		t.Fatalf("invalid reassignment mutated waiter: %+v", s.queued)
	}
	if _, err := s.ReassignPlacementRequest(req.RequestID, 1, "m", "", []string{"gpu-0"}); err == nil {
		t.Fatal("GPU UUIDs without mode accepted")
	}
	if len(s.queued) != 1 || s.queued[0].RequestID != req.RequestID {
		t.Fatalf("invalid GPU reassignment removed waiter: %+v", s.queued)
	}
}

func TestPlacement_ManualReassignReinsertsByPriority(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.cfg.Priority = map[string]int{"m": 10, "small": 0}
	f.gpus[0].External, f.gpus[1].External = 20*placementGiB, 20*placementGiB
	low := reqCh("small")
	low.Sequence = 1
	s.queued = []HandlerReq{low}
	high := reqCh("m")
	high.RequestID, high.Revision, high.Sequence = "reassigned-high", 1, 2
	s.active["m"] = &activeSwap{modelID: "m", waiters: []HandlerReq{high}}
	if _, err := s.ReassignPlacementRequest(high.RequestID, 1, "m", "", nil); err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if len(s.queued) != 2 || s.queued[0].RequestID != high.RequestID || s.queued[1].Model != "small" {
		t.Fatalf("reassigned queue order = %+v, want high priority first", s.queued)
	}
}

func TestPlacement_Manual_M02(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.Policy = PlacementPolicy{Mode: "prefer", GPUs: []string{"gpu-1"}}
	s.placement.cfg.Models["m"] = m
	s.OnRequest(reqCh("m"))
	if got := f.starts[0].plan.GPUs; len(got) != 1 || got[0] != "gpu-1" {
		t.Fatalf("prefer policy chose %v", got)
	}
}

func TestPlacement_Manual_M03(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.Policy = PlacementPolicy{Mode: "prefer", GPUs: []string{"gpu-1"}}
	s.placement.cfg.Models["m"] = m
	f.gpus[1].External = 20 * placementGiB
	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 || f.starts[0].plan.GPUs[0] != "gpu-0" || !strings.Contains(f.starts[0].plan.Detail, "fell back") {
		t.Fatalf("prefer fallback not explained: %+v", f.starts)
	}
}

func TestPlacement_Manual_M04(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.gpus[1].External = 20 * placementGiB
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.starts) != 0 || len(s.queued) != 1 {
		t.Fatalf("force policy fell back or interrupted: starts=%+v queue=%d", f.starts, len(s.queued))
	}
}

func TestPlacement_Manual_M05(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	f.gpus[1].Capacity = 8 * placementGiB
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.starts) != 0 || f.errored("") != 1 {
		t.Fatalf("invalid strict target was silently accepted: starts=%+v errors=%d", f.starts, f.errored(""))
	}
}

func TestPlacement_Manual_M07(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	elasticLoadPair(t, s, f)
	before := len(f.starts)
	if err := s.UpdatePlacementPolicy("m", PlacementPolicy{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	if len(f.starts) != before || len(f.stops) != 0 {
		t.Fatal("resetting policy moved or unloaded a model")
	}
}

func TestPlacement_Manual_M09(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	m := s.placement.cfg.Models["m"]
	m.MaxReplicas = 1
	s.placement.cfg.Models["m"] = m
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.starts) != 1 || len(s.queued)+f.errored("") != 1 {
		t.Fatalf("strict request duplicated/moved primary or vanished: starts=%+v queue=%d errors=%d", f.starts, len(s.queued), f.errored(""))
	}
}

func TestPlacement_Manual_M12(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 1)
	f.stopConfirms = true
	elasticLoadPair(t, s, f)
	s.OnRequest(reqCh("other"))
	if !s.placement.residents[ReplicaKey("m")].draining {
		t.Fatal("other queued model did not trigger a replica drain")
	}
	s.OnRequest(reqCh("m"))
	if f.errored("") != 0 {
		t.Fatalf("same-model request rejected during replica drain: %v", f.grants[len(f.grants)-1].err)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	// The older other-model request keeps FIFO priority and can require m to
	// reload after its primary becomes idle. Before SwapDone, the request must
	// remain queued or attached to that replacement rather than be rejected or
	// granted to the draining replica.
	if f.errored("") != 0 || f.served(ReplicaKey("m")) != 1 || (f.served("m") != 2 && s.active["m"] == nil && len(s.queued) == 0) {
		t.Fatalf("request was lost or served by draining replica: served=%d replica=%d queued=%d active=%v starts=%+v", f.served("m"), f.served(ReplicaKey("m")), len(s.queued), s.active, f.starts)
	}
}

func TestPlacement_Manual_M13(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.Request.Split = []int64{5 * placementGiB, 5 * placementGiB}
	m.Policy = PlacementPolicy{Mode: "split", GPUs: []string{"gpu-0", "gpu-1"}}
	s.placement.cfg.Models["m"] = m
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-0"))
	if len(f.starts) != 1 || f.starts[0].plan.Reason != ReasonDirectSingle || f.starts[0].plan.GPUs[0] != "gpu-0" {
		t.Fatalf("request force override did not take precedence over split policy: %+v", f.starts)
	}
}

func TestPlacement_Manual_M15(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	s.placement.cfg.Models["blocker"] = PlacementModel{Request: Request{LogicalID: "blocker", Signature: placementSignature(), Split: []int64{10 * placementGiB, 10 * placementGiB}}}
	s.OnRequest(reqCh("blocker"))
	before := len(f.starts)
	completeReplicaLoad(t, s, f, "blocker")
	s.OnRequest(reqCh("other"))
	if s.placement.claim == nil || s.placement.claim.canonical != "other" {
		t.Fatal("older request did not establish its placement claim")
	}
	s.OnRequest(reqChWithPlacement("m", "force", "gpu-1"))
	if len(f.starts) != before || len(s.queued) != 2 {
		t.Fatalf("manual override bypassed another model's capacity claim: starts=%d/%d queue=%d claim=%+v", len(f.starts), before, len(s.queued), s.placement.claim)
	}
}

func TestPlacement_Manual_M16(t *testing.T) {
	s, f, _ := elasticFixture(t, 3, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.Policy = PlacementPolicy{Mode: "prefer", GPUs: []string{"gpu-2"}}
	s.placement.cfg.Models["m"] = m
	f.gpus[0], f.gpus[2] = f.gpus[2], f.gpus[0]
	s.OnRequest(reqCh("m"))
	if got := f.starts[0].plan.GPUs; len(got) != 1 || got[0] != "gpu-2" {
		t.Fatalf("CUDA index permutation changed UUID target: %v", got)
	}
}

func reqChWithPlacement(model, mode string, gpus ...string) HandlerReq {
	req := reqCh(model)
	req.PlacementMode = mode
	req.GPUUUIDs = gpus
	return req
}

func TestReplicaETAPureEstimator(t *testing.T) {
	primary, replica, ok := ReplicaETA(3, 1, 1, 2*time.Second, 5*time.Second)
	if !ok || primary != 20*time.Second || replica != 7*time.Second {
		t.Fatalf("ETA = %v/%v/%v", primary, replica, ok)
	}
	if _, _, ok := ReplicaETA(0, 1, 1, 0, time.Second); ok {
		t.Fatal("estimated without load samples")
	}
	if _, _, ok := ReplicaETA(-1, 1, 1, time.Second, time.Second); ok {
		t.Fatal("accepted invalid active count")
	}
}

func TestFIFO_Elastic_UsesMeasuredETAAndMargin(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.ReplicaQueueThreshold = 0
	m.ReplicaMinSavings = 2 * time.Second
	s.placement.cfg.Models["m"] = m
	first := reqCh("m")
	first.Inference = true
	s.OnRequest(first)
	*clock = clock.Add(time.Second)
	completeReplicaLoad(t, s, f, "m")
	*clock = clock.Add(10 * time.Second)
	s.OnServeDone(ServeDoneEvent{ModelID: "m", Inference: true})
	if got := s.placement.timings["m"]; got.loads != 1 || got.services != 1 {
		t.Fatalf("scheduler did not collect both samples: %+v", got)
	}
	primaryUse := reqCh("m")
	s.OnRequest(primaryUse)
	f.gpus[1].Utilization.SampledAt = clock.Add(-time.Second)
	waiter := reqCh("m")
	s.OnRequest(waiter)
	if s.active[ReplicaKey("m")] == nil {
		t.Fatalf("9 second ETA saving did not clear the 2 second minimum: starts=%+v", f.starts)
	}
}

func TestFIFO_PlacementNonInferenceDoesNotTrainTimings(t *testing.T) {
	s, f, clock := elasticFixture(t, 2, 1, 0)
	s.OnRequest(reqCh("m"))
	*clock = clock.Add(time.Second)
	completeReplicaLoad(t, s, f, "m")
	if got := s.placement.timings["m"]; got.loads != 0 || got.services != 0 {
		t.Fatalf("non-inference model load trained timings: %+v", got)
	}
	*clock = clock.Add(time.Second)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if got := s.placement.timings["m"]; got.loads != 0 || got.services != 0 {
		t.Fatalf("non-inference model request trained timings: %+v", got)
	}
}

func TestFIFO_Elastic_InjectableETAEstimator(t *testing.T) {
	s, f, _ := elasticFixture(t, 2, 1, 0)
	m := s.placement.cfg.Models["m"]
	m.ReplicaMinSavings = 2 * time.Second
	s.placement.cfg.Models["m"] = m
	s.placement.timings["m"] = replicaTiming{load: time.Second, service: time.Second, loads: 1, services: 1}
	called := false
	var got [5]int64
	s.placement.cfg.EstimateReplicaETA = func(active, queued, limit int, load, service time.Duration) (time.Duration, time.Duration, bool) {
		called = true
		got = [5]int64{int64(active), int64(queued), int64(limit), int64(load), int64(service)}
		return 3 * time.Second, 2 * time.Second, true
	}
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	s.OnRequest(reqCh("m"))
	if !called || s.active[ReplicaKey("m")] != nil {
		t.Fatalf("injected ETA did not suppress a below-margin replica: called=%v args=%v starts=%+v", called, got, f.starts)
	}
}

func TestFIFO_Elastic_ReplicaEvictedBeforePrimary(t *testing.T) {
	now := placementNow
	gpus := fifoReplicaGPUs(now, 2)
	primaryVector := []int64{10 * placementGiB, 0}
	replicaVector := []int64{0, 10 * placementGiB}
	snapshot := Snapshot{GPUs: gpus, Instances: []Instance{
		{Key: "m", LogicalID: "m", Signature: placementSignature(), State: InstanceReady, Vector: primaryVector, LastActive: now.Add(-time.Hour)},
		{Key: ReplicaKey("m"), LogicalID: "m", Signature: placementSignature(), State: InstanceReady, Vector: replicaVector, LastActive: now, Opportunistic: true},
	}}
	decision := (PhysicalPlanner{}).Plan(now, snapshot, Request{LogicalID: "other", Signature: placementSignature(), Single: 15 * placementGiB})
	if decision.Action != ActionLoad || len(decision.Victims) != 1 || decision.Victims[0].Instance != ReplicaKey("m") {
		t.Fatalf("planner did not prefer the eligible replica: %+v", decision)
	}
}
