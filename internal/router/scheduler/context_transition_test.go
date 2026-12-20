package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

func contextTransitionFixture(t *testing.T, queueTimeout time.Duration) (*FIFO, *evictionEffects, *time.Time) {
	t.Helper()
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now)[:1])
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 16384
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": model}, &now, 0)
	s.placement.cfg.QueueTimeout = queueTimeout
	return s, f, &now
}

func loadContextResident(t *testing.T, s *FIFO, f *evictionEffects, contextTokens int, finish bool) {
	t.Helper()
	req := reqCh("m")
	req.ContextTokens = contextTokens
	s.OnRequest(req)
	if len(f.starts) != 1 {
		t.Fatalf("initial starts = %d, want one", len(f.starts))
	}
	start := f.starts[0]
	if start.plan.Context != contextTokens {
		t.Fatalf("initial context = %d, want %d", start.plan.Context, contextTokens)
	}
	f.setState(start.model, process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation})
	if finish {
		s.OnServeDone(ServeDoneEvent{ModelID: start.model})
	}
}

func TestFIFO_PlacementAuthorizedContextChangeReloadsIdleResident(t *testing.T) {
	s, f, _ := contextTransitionFixture(t, 0)
	loadContextResident(t, s, f, 16384, true)

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)

	if len(f.stops) != 1 || len(f.stops[0].ids) != 1 || f.stops[0].ids[0] != "m" {
		t.Fatalf("stops = %+v, want the incompatible idle resident m", f.stops)
	}
	if len(f.starts) != 2 || f.starts[1].plan.Context != 65536 {
		t.Fatalf("starts = %+v, want a reload at context 65536", f.starts)
	}
	if resident := s.placement.residents["m"]; resident == nil || resident.signature.Context != 65536 {
		t.Fatalf("resident = %+v, want context 65536", resident)
	}
}

func TestFIFO_PlacementContextTransitionFailureTerminatesManualRequest(t *testing.T) {
	s, _, _ := contextTransitionFixture(t, 0)
	req := reqCh("m")
	s.reserved["m"] = 1
	req.RequestID = "context-failure"
	req.Revision = 1
	s.placement.manualRequests[req.RequestID] = ManualRequestStatus{ID: req.RequestID, Revision: 1, State: "pending"}
	s.failContextTransition(req, "m", fmt.Errorf("stop failed"))
	if got := s.placement.manualRequests[req.RequestID].State; got != "error" {
		t.Fatalf("manual state = %q, want error", got)
	}
}

func TestFIFO_PlacementAuthorizedContextChangeResolvesAliasToCanonical(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now)[:1])
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 16384
	cfg := placementConfig(f.fakePlacementEffects, &now, map[string]PlacementModel{"m": model})
	cfg.Aliases = map[string]string{"friendly": "m"}
	s := newPlacementFIFO(t, cfg, f.fakePlacementEffects)

	initial := reqCh("friendly")
	initial.ContextTokens = 16384
	s.OnRequest(initial)
	start := f.starts[0]
	f.setState(start.model, process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation})
	s.OnServeDone(ServeDoneEvent{ModelID: start.model})

	request := reqCh("friendly")
	request.ContextTokens = 65536
	s.OnRequest(request)
	if len(f.stops) != 1 || f.stops[0].ids[0] != "m" || f.starts[len(f.starts)-1].model != "m" {
		t.Fatalf("alias transition used noncanonical identity: stops=%+v starts=%+v", f.stops, f.starts)
	}
	if _, ok := s.placement.contextTransitions["m"]; ok {
		t.Fatal("canonical context transition claim remained after reload")
	}
}

func TestFIFO_PlacementAuthorizedContextChangeDrainsActiveWork(t *testing.T) {
	s, f, _ := contextTransitionFixture(t, 0)
	loadContextResident(t, s, f, 16384, false)

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)
	if len(f.stops) != 0 || len(f.starts) != 1 || len(s.queued) != 1 {
		t.Fatalf("transition interrupted active work: stops=%+v starts=%d queued=%d", f.stops, len(f.starts), len(s.queued))
	}
	if _, ok := s.placement.contextTransitions["m"]; !ok {
		t.Fatal("active context transition has no queue barrier")
	}

	s.OnRequest(reqCh("m"))
	if len(f.grants) != 1 || len(s.queued) != 2 {
		t.Fatalf("later default request bypassed transition: grants=%d queued=%d", len(f.grants), len(s.queued))
	}

	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.stops) != 1 || len(f.starts) != 2 || f.starts[1].plan.Context != 65536 {
		t.Fatalf("drain did not reload requested context: stops=%+v starts=%+v", f.stops, f.starts)
	}
	if _, ok := s.placement.contextTransitions["m"]; ok {
		t.Fatal("context transition claim remained after load started")
	}
}

func TestFIFO_PlacementContextTransitionCancelReleasesBarrier(t *testing.T) {
	s, f, _ := contextTransitionFixture(t, 0)
	loadContextResident(t, s, f, 16384, false)

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)
	defaultRequest := reqCh("m")
	s.OnRequest(defaultRequest)
	s.OnCancel(request)
	if _, ok := s.placement.contextTransitions["m"]; ok {
		t.Fatal("cancelled transition retained its barrier")
	}
	if len(f.stops) != 0 || s.placement.residents["m"].signature.Context != 16384 {
		t.Fatalf("cancellation altered resident: stops=%+v resident=%+v", f.stops, s.placement.residents["m"])
	}

	if len(f.grants) != 2 || f.grants[1].err != nil {
		t.Fatalf("queued default request did not drain after cancellation: %+v", f.grants)
	}
}

func TestFIFO_PlacementContextTransitionTimeoutReleasesBarrier(t *testing.T) {
	s, f, now := contextTransitionFixture(t, time.Second)
	loadContextResident(t, s, f, 16384, false)

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)
	*now = now.Add(2 * time.Second)
	s.OnPlacementTimer()
	if _, ok := s.placement.contextTransitions["m"]; ok {
		t.Fatal("timed-out transition retained its barrier")
	}
	if len(f.stops) != 0 || s.placement.residents["m"].signature.Context != 16384 {
		t.Fatalf("timeout altered resident: stops=%+v resident=%+v", f.stops, s.placement.residents["m"])
	}
	if got := f.errored("m"); got != 1 {
		t.Fatalf("timed-out request errors = %d, want 1", got)
	}
}

func TestFIFO_PlacementContextTransitionStopFailureKeepsAccounting(t *testing.T) {
	s, f, _ := contextTransitionFixture(t, 0)
	loadContextResident(t, s, f, 16384, true)
	f.stopErr["m"] = true

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)
	resident := s.placement.residents["m"]
	if resident == nil || resident.state != InstanceSaturated || resident.signature.Context != 16384 {
		t.Fatalf("unconfirmed resident accounting was lost: %+v", resident)
	}
	if len(f.starts) != 1 || f.errored("m") != 1 {
		t.Fatalf("stop failure started a replacement or missed error: starts=%d errors=%d", len(f.starts), f.errored("m"))
	}
	if _, ok := s.placement.contextTransitions["m"]; ok {
		t.Fatal("failed transition retained its claim")
	}
}

func TestFIFO_PlacementContextTransitionRejectsUnviablePlanBeforeStopping(t *testing.T) {
	s, f, _ := contextTransitionFixture(t, 0)
	loadContextResident(t, s, f, 16384, true)
	model := s.placement.cfg.Models["m"]
	model.Request.Single = 25 * placementGiB
	s.placement.cfg.Models["m"] = model

	request := reqCh("m")
	request.ContextTokens = 65536
	s.OnRequest(request)
	if len(f.stops) != 0 || len(f.starts) != 1 {
		t.Fatalf("unviable context plan stopped or started a process: stops=%+v starts=%+v", f.stops, f.starts)
	}
	if f.errored("m") != 1 || s.placement.residents["m"].signature.Context != 16384 {
		t.Fatalf("unviable context plan changed resident or missed error: grants=%+v", f.grants)
	}
}

func TestFIFO_PlacementContextTransitionBoundsStopByQueueDeadline(t *testing.T) {
	s, f, now := contextTransitionFixture(t, time.Second)
	s.placement.cfg.StopTimeout = 30 * time.Second
	loadContextResident(t, s, f, 16384, true)
	f.onStop = func() { *now = now.Add(2 * time.Second) }
	req := reqCh("m")
	req.ContextTokens = 65536
	s.OnRequest(req)
	if len(f.stops) != 1 || f.stops[0].timeout != time.Second {
		t.Fatalf("stop timeout=%v, want remaining queue deadline 1s", f.stops)
	}
	if len(f.starts) != 1 {
		t.Fatalf("expired transition started replacement: %+v", f.starts)
	}
	if f.errored("m") != 1 {
		t.Fatalf("expired transition errors=%d, want 1", f.errored("m"))
	}
}
