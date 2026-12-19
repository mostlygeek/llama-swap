package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// newReplicaFIFO builds a placement FIFO whose per-process concurrency limit
// is limit for every canonical model. Tests are synchronous: no sleeps, no
// real GPU, process or network.
func newReplicaFIFO(t *testing.T, f *fakePlacementEffects, models map[string]PlacementModel, aliases map[string]string, limit int) (*FIFO, *time.Time) {
	t.Helper()
	return newReplicaFIFOWithQueueTimeout(t, f, models, aliases, limit, 0)
}

func newReplicaFIFOWithQueueTimeout(t *testing.T, f *fakePlacementEffects, models map[string]PlacementModel, aliases map[string]string, limit int, timeout time.Duration) (*FIFO, *time.Time) {
	t.Helper()
	now := placementNow
	cfg := placementConfig(f, &now, models)
	cfg.Aliases = aliases
	cfg.QueueTimeout = timeout
	modelCfg := make(map[string]config.ModelConfig, len(models))
	for id := range models {
		modelCfg[id] = config.ModelConfig{ConcurrencyLimit: limit}
	}
	s := NewFIFO("replica-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, modelCfg, f)
	if err := s.EnablePlacement(cfg); err != nil {
		t.Fatalf("EnablePlacement: %v", err)
	}
	return s, &now
}

func replicaModel(single int64, maxReplicas int) PlacementModel {
	model := placementModel(single)
	model.MaxReplicas = maxReplicas
	return model
}

func fifoReplicaGPUs(now time.Time, count int) []GPU {
	gpus := placementFreshGPUs(now)
	for len(gpus) < count {
		gpus = append(gpus, GPU{
			UUID:     fmt.Sprintf("gpu-%d", len(gpus)),
			Rank:     len(gpus),
			Capacity: 24 * placementGiB,
			Margin:   placementGiB,
		})
	}
	return gpus[:count]
}

// completeReplicaLoad marks one physical instance ready and reports its swap
// done through the generation the scheduler launched.
func completeReplicaLoad(t *testing.T, s *FIFO, f *fakePlacementEffects, physical string) {
	t.Helper()
	f.setState(physical, process.StateReady)
	s.OnSwapDone(f.done(physical, nil))
}

func replicaContext(caller string) context.Context {
	return swaputil.SetContext(context.Background(), swaputil.ReqContextData{
		ModelID:  "m",
		Metadata: map[string]string{"model": "m", "caller": caller},
	})
}

// errorResponders counts error grants per original request channel. A private
// physical ID is never a request identity, so assertions use Respond.
func errorResponders(f *fakePlacementEffects) map[chan HandlerResp]int {
	out := make(map[chan HandlerResp]int)
	for _, grant := range f.grants {
		if grant.err != nil {
			out[grant.req.Respond]++
		}
	}
	return out
}

func lastGrant(t *testing.T, f *fakePlacementEffects) placementGrant {
	t.Helper()
	if len(f.grants) == 0 {
		t.Fatal("no grants recorded")
	}
	return f.grants[len(f.grants)-1]
}

// TestFIFO_PlacementReplicaBarrierSequence drives the approved barrier:
// A loads and serves on the primary, B (an alias) starts a second copy on the
// other empty GPU, C uses the ready A while B loads, and D chooses the less
// busy B. It also checks exact slot release and that a third GPU never gets a
// third copy.
func TestFIFO_PlacementReplicaBarrierSequence(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 3))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)},
		map[string]string{"alias-m": "m"}, 10)
	replica := ReplicaKey("m")

	// A starts on gpu-0 and then serves.
	a := reqChWithCtx("m", replicaContext("A"))
	s.OnRequest(a)
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts after A, want 1", len(f.starts))
	}
	assertGPU(t, f.starts[0], "gpu-0")
	completeReplicaLoad(t, s, f, "m")
	if f.served("m") != 1 || s.inFlight["m"] != 1 || s.reserved["m"] != 1 {
		t.Fatalf("A not served exactly once: served=%d inFlight=%d reserved=%d", f.served("m"), s.inFlight["m"], s.reserved["m"])
	}

	// B arrives concurrently through an alias: the second copy starts on the
	// other empty GPU.
	b := reqChWithCtx("alias-m", replicaContext("B"))
	s.OnRequest(b)
	if len(f.starts) != 2 || f.starts[1].model != replica {
		t.Fatalf("B did not start the second copy: starts=%+v", f.starts)
	}
	assertGPU(t, f.starts[1], "gpu-1")
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after A and B admitted, want 2", s.reserved["m"])
	}

	// C arrives while B is loading: it must use the ready A, not join B.
	c := reqChWithCtx("m", replicaContext("C"))
	s.OnRequest(c)
	latest := lastGrant(t, f)
	if latest.err != nil || latest.model != "m" || latest.req.Respond != c.Respond {
		t.Fatalf("C was not served by the ready primary: %+v", latest)
	}
	if s.inFlight["m"] != 2 || s.inFlight[replica] != 0 {
		t.Errorf("inFlight primary=%d replica=%d after C, want 2/0", s.inFlight["m"], s.inFlight[replica])
	}

	// B finishes loading and serves its own alias caller.
	completeReplicaLoad(t, s, f, replica)
	grants := f.servedGrants(replica)
	if len(grants) != 1 || grants[0].req.Respond != b.Respond {
		t.Fatalf("B not served on the second copy: %+v", grants)
	}
	data, ok := swaputil.ReadContext(grants[0].req.Ctx)
	if !ok || data.Metadata["caller"] != "B" {
		t.Errorf("alias metadata lost on replica grant: %+v", data)
	}
	if s.inFlight[replica] != 1 {
		t.Errorf("inFlight replica = %d after B served, want 1", s.inFlight[replica])
	}

	// D chooses the less busy second copy, and still no third copy starts even
	// though gpu-2 is empty.
	d := reqChWithCtx("m", replicaContext("D"))
	s.OnRequest(d)
	latest = lastGrant(t, f)
	if latest.err != nil || latest.model != replica || latest.req.Respond != d.Respond {
		t.Fatalf("D not served by the less busy replica: %+v", latest)
	}
	if len(f.starts) != 2 {
		t.Errorf("third copy started: %+v", f.starts)
	}

	// Exact slot release: two primaries and two replicas, one slot each.
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 3 || s.inFlight["m"] != 1 {
		t.Errorf("after first primary done reserved=%d inFlight=%d, want 3/1", s.reserved["m"], s.inFlight["m"])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 2 || s.inFlight["m"] != 0 {
		t.Errorf("after second primary done reserved=%d inFlight=%d, want 2/0", s.reserved["m"], s.inFlight["m"])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: replica})
	if s.reserved["m"] != 1 || s.inFlight[replica] != 1 {
		t.Errorf("after first replica done reserved=%d inFlight=%d, want 1/1", s.reserved["m"], s.inFlight[replica])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: replica})
	if s.reserved["m"] != 0 || s.inFlight[replica] != 0 {
		t.Errorf("after second replica done reserved=%d inFlight=%d, want 0/0", s.reserved["m"], s.inFlight[replica])
	}
}

// TestFIFO_PlacementReplicaColdConcurrentCoalesces proves initial concurrent
// cold calls coalesce onto the first load instead of launching a second copy;
// once that load is ready the burst fans out so the extra caller gets the
// second copy instead of saturating one process.
func TestFIFO_PlacementReplicaColdConcurrentCoalesces(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	first := reqCh("m")
	second := reqCh("m")
	s.OnRequest(first)
	s.OnRequest(second)

	if len(f.starts) != 1 {
		t.Fatalf("cold concurrency launched %d copies, want 1", len(f.starts))
	}
	if sw := s.active["m"]; sw == nil || len(sw.waiters) != 2 {
		t.Fatalf("second caller did not coalesce onto the first load: %+v", sw)
	}
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d, want 2", s.reserved["m"])
	}

	completeReplicaLoad(t, s, f, "m")
	if f.served("m") != 1 {
		t.Errorf("served primary = %d after burst completion, want 1", f.served("m"))
	}
	if len(f.starts) != 2 || f.starts[1].model != replica {
		t.Fatalf("burst did not fan out onto the second copy: %+v", f.starts)
	}
	completeReplicaLoad(t, s, f, replica)
	if f.served(replica) != 1 {
		t.Errorf("served replica = %d, want 1", f.served(replica))
	}
}

// TestFIFO_PlacementReplicaSaturation covers per-physical caps at grant, the
// doubled logical admission cap, queue overflow until replan, and both copies
// being busy.
func TestFIFO_PlacementReplicaSaturation(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 1)
	replica := ReplicaKey("m")

	if got := s.logicalLimit("m"); got != 2 {
		t.Fatalf("logicalLimit = %d, want twice the per-process limit", got)
	}

	a := reqCh("m")
	s.OnRequest(a)
	b := reqCh("m")
	s.OnRequest(b)
	if len(f.starts) != 1 {
		t.Fatalf("second copy started while primary was loading: %+v", f.starts)
	}
	if len(s.queued) != 1 || s.queued[0].Respond != b.Respond {
		t.Fatalf("second caller not queued at the physical cap: %v", s.queued)
	}

	c := reqCh("m")
	s.OnRequest(c)
	assertAdmission429(t, c)

	completeReplicaLoad(t, s, f, "m")
	if s.inFlight["m"] != 1 {
		t.Fatalf("inFlight primary = %d, want 1", s.inFlight["m"])
	}
	// The queued overflow is replanned onto the empty GPU.
	if len(f.starts) != 2 || f.starts[1].model != replica {
		t.Fatalf("overflow was not replanned onto the second copy: %+v", f.starts)
	}
	completeReplicaLoad(t, s, f, replica)
	if s.inFlight[replica] != 1 {
		t.Fatalf("inFlight replica = %d, want 1", s.inFlight[replica])
	}

	// Both copies are busy at their physical cap: the logical cap rejects.
	d := reqCh("m")
	s.OnRequest(d)
	assertAdmission429(t, d)
	if len(f.starts) != 2 {
		t.Errorf("third copy started: %+v", f.starts)
	}

	// Freeing the primary admits and serves the next caller there.
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	e := reqCh("m")
	s.OnRequest(e)
	latest := lastGrant(t, f)
	if latest.err != nil || latest.model != "m" || latest.req.Respond != e.Respond {
		t.Errorf("next caller not served by the freed primary: %+v", latest)
	}
}

// TestFIFO_PlacementReplicaLogicalLimitNoOverflow checks the doubled cap is
// clamped instead of overflowing, and that legacy models keep the plain cap.
func TestFIFO_PlacementReplicaLogicalLimitNoOverflow(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{
		"m":      replicaModel(10*placementGiB, 2),
		"legacy": replicaModel(10*placementGiB, 0),
	}, nil, 3)

	if got := s.logicalLimit("m"); got != 6 {
		t.Errorf("logicalLimit(m) = %d, want 6", got)
	}
	if got := s.logicalLimit("legacy"); got != 3 {
		t.Errorf("logicalLimit(legacy) = %d, want the single-copy limit 3", got)
	}

	s.limits["m"] = math.MaxInt
	if got := s.logicalLimit("m"); got != math.MaxInt {
		t.Errorf("logicalLimit overflowed: got %d, want MaxInt", got)
	}
}

// TestFIFO_PlacementReplicaErrorIsolation fans a two-caller burst out (one on
// the primary, one on the second copy), serves B on the primary's free slot,
// coalesces C onto the loading second copy, then fails it. Only the second
// copy's waiters fail, by their own Respond identity, and the primary stays
// intact.
func TestFIFO_PlacementReplicaErrorIsolation(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 2)
	replica := ReplicaKey("m")

	// Two cold callers coalesce; at ready the burst fans out.
	a1 := reqCh("m")
	a2 := reqCh("m")
	s.OnRequest(a1)
	s.OnRequest(a2)
	completeReplicaLoad(t, s, f, "m")
	if s.inFlight["m"] != 1 {
		t.Fatalf("inFlight primary = %d after fanout, want 1", s.inFlight["m"])
	}
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 1 {
		t.Fatalf("secondary load not tracked with the second caller: %+v", sw)
	}

	b := reqCh("m")
	s.OnRequest(b)
	if latest := lastGrant(t, f); latest.err != nil || latest.model != "m" || latest.req.Respond != b.Respond {
		t.Fatalf("B was not served by the primary's free slot: %+v", latest)
	}
	c := reqCh("m")
	s.OnRequest(c)
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 2 {
		t.Fatalf("C did not coalesce onto the loading second copy: %+v", sw)
	}

	loadErr := fmt.Errorf("secondary failed")
	f.setState(replica, process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: replica, Generation: f.done(replica, loadErr).Generation, Err: loadErr})

	if _, ok := s.placement.residents[replica]; ok {
		t.Errorf("failed secondary resident still tracked")
	}
	if resident := s.placement.residents["m"]; resident == nil || resident.state != InstanceReady {
		t.Errorf("primary resident disturbed by secondary failure: %+v", resident)
	}
	if s.inFlight["m"] != 2 || s.reserved["m"] != 4 || len(s.queued) != 2 {
		t.Errorf("failed replica waiters were not retained for one retry: inFlight=%d reserved=%d queued=%d", s.inFlight["m"], s.reserved["m"], len(s.queued))
	}

	errors := errorResponders(f)
	if len(errors) != 0 {
		t.Errorf("secondary waiters failed before alternate-GPU retry could drain: %v", errors)
	}
	if errors[a1.Respond] != 0 {
		t.Errorf("primary waiter was failed by the secondary error")
	}
	if f.served(replica) != 0 {
		t.Errorf("failed secondary served a caller")
	}

	// The primary keeps serving: completing active requests drains the retry
	// waiters there, with no third process and no duplicate slot.
	f.gpus[1].Active = true
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if f.served("m") != 3 || len(s.queued) != 1 {
		t.Fatalf("first primary completion did not advance one retry waiter: served=%d queued=%d", f.served("m"), len(s.queued))
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if f.served("m") != 4 || len(s.queued) != 0 {
		t.Fatalf("second primary completion did not drain remaining retry waiter: served=%d queued=%d", f.served("m"), len(s.queued))
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	e := reqCh("m")
	s.OnRequest(e)
	latest := lastGrant(t, f)
	if latest.err != nil || latest.model != "m" || latest.req.Respond != e.Respond {
		t.Errorf("primary did not keep serving after the secondary failure: %+v", latest)
	}
}

// TestFIFO_PlacementReplicaCancellationIsolation proves cancelling a second
// copy's waiter releases only that slot; the primary remains served.
func TestFIFO_PlacementReplicaCancellationIsolation(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")

	ctx, cancel := context.WithCancel(context.Background())
	b := reqChWithCtx("m", ctx)
	s.OnRequest(b)
	if s.reserved["m"] != 2 {
		t.Fatalf("reserved[m] = %d before cancellation, want 2", s.reserved["m"])
	}
	cancel()
	s.OnCancel(b)
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after cancelling replica waiter, want 1", s.reserved["m"])
	}
	if s.inFlight["m"] != 1 {
		t.Errorf("primary inFlight disturbed by replica cancellation: %d", s.inFlight["m"])
	}

	completeReplicaLoad(t, s, f, replica)
	if f.served(replica) != 0 {
		t.Errorf("cancelled replica caller was served")
	}
}

// TestFIFO_PlacementReplicaUnloadTargetsBoth proves unloading a logical ID
// stops every copy and clears both residents, while a single-copy model still
// stops only its primary.
func TestFIFO_PlacementReplicaUnloadTargetsBoth(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{
		"m":      replicaModel(10*placementGiB, 2),
		"legacy": replicaModel(10*placementGiB, 0),
	}, map[string]string{"alias-m": "m"}, 10)
	replica := ReplicaKey("m")

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")
	b := reqCh("m")
	s.OnRequest(b)

	s.OnUnload([]string{"alias-m"}, time.Second)
	if len(f.stops) != 1 {
		t.Fatalf("got %d stop calls, want 1", len(f.stops))
	}
	want := []string{"m", replica}
	if len(f.stops[0].ids) != len(want) || f.stops[0].ids[0] != want[0] || f.stops[0].ids[1] != want[1] {
		t.Errorf("unload stopped %v, want %v", f.stops[0].ids, want)
	}
	if len(s.placement.residents) != 0 {
		t.Errorf("residents left after unload: %v", s.placement.residents)
	}
	if len(s.active) != 0 {
		t.Errorf("active swaps left after unload: %v", s.active)
	}
	if errors := errorResponders(f); errors[b.Respond] != 1 || len(errors) != 1 {
		t.Errorf("secondary waiter did not get exactly one unload error: %v", errors)
	}

	// The primary caller was already serving: its slot stays until it finishes.
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after unload, want the serving primary slot", s.reserved["m"])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after serving primary finished, want 0", s.reserved["m"])
	}

	// A single-copy model unloads only its primary key.
	f.stops = nil
	s.OnUnload([]string{"legacy"}, time.Second)
	if len(f.stops) != 1 || len(f.stops[0].ids) != 1 || f.stops[0].ids[0] != "legacy" {
		t.Errorf("single-copy unload stopped %v, want [legacy]", f.stops)
	}
}

// TestFIFO_PlacementReplicaShutdown proves shutdown drains waiters of every
// copy and clears all physical accounting.
func TestFIFO_PlacementReplicaShutdown(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")
	b := reqCh("m")
	s.OnRequest(b)

	s.OnShutdown(fmt.Errorf("shutdown"))
	errors := errorResponders(f)
	if errors[b.Respond] != 1 || len(errors) != 1 {
		t.Errorf("secondary waiter not released exactly once at shutdown: %v", errors)
	}
	if len(s.active) != 0 || s.queued != nil || len(s.placement.residents) != 0 || len(s.placement.logicalByPhysical) != 0 {
		t.Errorf("shutdown left state: active=%v queued=%v residents=%v mapping=%v", s.active, s.queued, s.placement.residents, s.placement.logicalByPhysical)
	}
}

// TestFIFO_PlacementReplicaKeyCollisions proves private replica keys cannot
// collide with client-requestable IDs and that MaxReplicas is validated.
func TestFIFO_PlacementReplicaKeyCollisions(t *testing.T) {
	now := placementNow
	base := func() (*fakePlacementEffects, PlacementConfig, *FIFO) {
		f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)})
		s := NewFIFO("replica-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, f)
		return f, cfg, s
	}

	if ReplicaKey("m") == "m" {
		t.Fatal("replica key must differ from the primary key")
	}
	if got := ReplicaKey("m"); got != "m"+replicaKeySuffix {
		t.Fatalf("ReplicaKey(m) = %q, want the deterministic private suffix", got)
	}

	t.Run("canonical collision", func(t *testing.T) {
		_, cfg, s := base()
		cfg.Models[ReplicaKey("m")] = replicaModel(10*placementGiB, 0)
		if err := s.EnablePlacement(cfg); err == nil {
			t.Error("expected error when a canonical ID equals a replica key")
		}
	})
	t.Run("alias collision", func(t *testing.T) {
		_, cfg, s := base()
		cfg.Aliases = map[string]string{ReplicaKey("m"): "m"}
		if err := s.EnablePlacement(cfg); err == nil {
			t.Error("expected error when an alias equals a replica key")
		}
	})
	t.Run("non-opt-in does not reserve the namespace", func(t *testing.T) {
		_, cfg, s := base()
		cfg.Models["m"] = replicaModel(10*placementGiB, 0)
		cfg.Models[ReplicaKey("m")] = replicaModel(10*placementGiB, 0)
		if err := s.EnablePlacement(cfg); err != nil {
			t.Fatalf("non-opt-in model should not reserve the replica namespace: %v", err)
		}
		if got := s.placement.canonical(ReplicaKey("m")); got != ReplicaKey("m") {
			t.Errorf("replica-named canonical ID resolved to %q", got)
		}
	})
	t.Run("invalid max replicas", func(t *testing.T) {
		_, cfg, s := base()
		cfg.Models["m"] = replicaModel(10*placementGiB, 3)
		if err := s.EnablePlacement(cfg); err == nil {
			t.Error("expected error for MaxReplicas above two")
		}
	})
}

// TestFIFO_PlacementReplicaNoBypass proves a new request cannot start a replica
// while older demand is still queued.
func TestFIFO_PlacementReplicaNoBypass(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")

	// Seed an older pending caller, as a previous drain would have left it.
	older := reqCh("m")
	s.queued = append(s.queued, older)
	s.reserved["m"]++

	newer := reqCh("m")
	s.OnRequest(newer)
	if len(f.starts) != 1 {
		t.Fatalf("replica started ahead of older queued demand: %+v", f.starts)
	}
	if len(s.queued) != 2 || s.queued[1].Respond != newer.Respond {
		t.Errorf("newer request did not stay queued behind older demand: %v", s.queued)
	}
}

// TestFIFO_PlacementReplicaLateServeDoneAfterUnload proves the physical
// mapping survives unload, so a late OnServeDone for either copy still
// releases the logical reservation exactly once.
func TestFIFO_PlacementReplicaLateServeDoneAfterUnload(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")
	b := reqCh("m")
	s.OnRequest(b)
	completeReplicaLoad(t, s, f, replica)
	if s.inFlight["m"] != 1 || s.inFlight[replica] != 1 {
		t.Fatalf("both copies not serving: primary=%d replica=%d", s.inFlight["m"], s.inFlight[replica])
	}

	s.OnUnload([]string{"m"}, time.Second)
	if _, ok := s.placement.logicalByPhysical[replica]; !ok {
		t.Fatalf("replica mapping dropped at unload")
	}
	if _, ok := s.placement.logicalByPhysical["m"]; !ok {
		t.Fatalf("primary mapping dropped at unload")
	}

	s.OnServeDone(ServeDoneEvent{ModelID: replica})
	if s.reserved["m"] != 1 || s.inFlight[replica] != 0 {
		t.Errorf("late secondary serve done: reserved=%d inFlight=%d, want 1/0", s.reserved["m"], s.inFlight[replica])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("late primary serve done: reserved=%d inFlight=%d, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
}

// TestFIFO_PlacementReplicaDrainsOnPartialSlotRelease proves the queue is
// retried as soon as one slot frees, even while the instance still has other
// requests in flight.
func TestFIFO_PlacementReplicaDrainsOnPartialSlotRelease(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 2)
	replica := ReplicaKey("m")

	a1 := reqCh("m")
	a2 := reqCh("m")
	s.OnRequest(a1)
	s.OnRequest(a2)
	// The burst fans out: a1 serves on the primary, a2 waits on the second copy.
	completeReplicaLoad(t, s, f, "m")
	if s.inFlight["m"] != 1 {
		t.Fatalf("primary not serving the first burst caller: inFlight=%d", s.inFlight["m"])
	}

	// B fills the primary's remaining slot while the second copy loads.
	b := reqCh("m")
	s.OnRequest(b)
	if s.inFlight["m"] != 2 {
		t.Fatalf("primary not saturated: inFlight=%d", s.inFlight["m"])
	}
	completeReplicaLoad(t, s, f, replica)

	// Seed an older pending caller, as a cap overflow would have left it.
	c := reqCh("m")
	s.queued = append(s.queued, c)
	s.reserved["m"]++

	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	latest := lastGrant(t, f)
	if latest.req.Respond != c.Respond || latest.model != "m" || latest.err != nil {
		t.Errorf("queued caller not served when a slot freed below the limit: %+v", latest)
	}
	if s.inFlight["m"] != 2 {
		t.Errorf("inFlight primary = %d after serving the queued caller, want 2", s.inFlight["m"])
	}
}

// TestFIFO_PlacementReplicaBlockedBehindOlderDemand proves a second copy is
// blocked by older queued demand based on resident count, even when the
// primary key is free while the second copy is the one serving.
func TestFIFO_PlacementReplicaBlockedBehindOlderDemand(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")
	b := reqCh("m")
	s.OnRequest(b)
	completeReplicaLoad(t, s, f, replica)

	// The primary process stops while the second copy keeps serving.
	f.setState("m", process.StateStopped)

	older := reqCh("m")
	s.queued = append(s.queued, older)
	s.reserved["m"]++

	newer := reqCh("m")
	s.OnRequest(newer)
	if len(f.starts) != 2 {
		t.Fatalf("started a copy ahead of older queued demand: %+v", f.starts)
	}
	if len(s.queued) != 2 || s.queued[1].Respond != newer.Respond {
		t.Errorf("newer request bypassed older demand: %v", s.queued)
	}
}

// physicalRunningEffects exposes a physical process snapshot while the public
// RunningModels list stays empty, as the router does for hidden replicas.
type physicalRunningEffects struct {
	*fakePlacementEffects
	physical map[string]process.ProcessState
}

func (f *physicalRunningEffects) PlacementRunningModels() map[string]process.ProcessState {
	return f.physical
}

// TestFIFO_PlacementPhysicalRunningSnapshot proves enable and reconcile use
// the optional physical snapshot and fall back to the public list.
func TestFIFO_PlacementPhysicalRunningSnapshot(t *testing.T) {
	now := placementNow
	newFIFO := func(effects PlacementEffects, gpus func() []GPU) (*FIFO, PlacementConfig) {
		cfg := PlacementConfig{
			Models: map[string]PlacementModel{"m": replicaModel(10*placementGiB, 0)},
			Clock:  func() time.Time { return now },
			GPUs:   gpus,
		}
		return NewFIFO("physical-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, effects), cfg
	}

	t.Run("enable uses the physical snapshot", func(t *testing.T) {
		base := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		effects := &physicalRunningEffects{fakePlacementEffects: base, physical: map[string]process.ProcessState{"foreign": process.StateReady}}
		s, cfg := newFIFO(effects, func() []GPU { return base.gpus })
		if len(base.RunningModels()) != 0 {
			t.Fatal("public list unexpectedly reports the foreign process")
		}
		if err := s.EnablePlacement(cfg); err == nil {
			t.Error("expected enable to reject a process only visible in the physical snapshot")
		}
	})

	t.Run("reconcile uses the physical snapshot", func(t *testing.T) {
		base := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		effects := &physicalRunningEffects{fakePlacementEffects: base, physical: map[string]process.ProcessState{}}
		s, cfg := newFIFO(effects, func() []GPU { return base.gpus })
		if err := s.EnablePlacement(cfg); err != nil {
			t.Fatalf("EnablePlacement: %v", err)
		}

		effects.physical["foreign"] = process.StateReady
		r := reqCh("m")
		s.OnRequest(r)
		if !s.placement.unaccounted {
			t.Error("unexpected physical process not flagged")
		}
		if len(s.queued) != 1 {
			t.Errorf("request not deferred: %v", s.queued)
		}
	})

	t.Run("fallback uses the public list", func(t *testing.T) {
		base := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		base.setState("foreign", process.StateReady)
		s, cfg := newFIFO(base, func() []GPU { return base.gpus })
		if err := s.EnablePlacement(cfg); err == nil {
			t.Error("expected fallback public list to reject the running process")
		}
	})
}

// servedGrantsFor returns the successful serve grants delivered to one
// original request identity.
func servedGrantsFor(f *fakePlacementEffects, req HandlerReq) []placementGrant {
	var out []placementGrant
	for _, grant := range f.grants {
		if grant.err == nil && grant.serve && grant.req.Respond == req.Respond {
			out = append(out, grant)
		}
	}
	return out
}

// TestFIFO_PlacementFanoutBurstColdSimultaneous drives the real workload: four
// simultaneous cold callers for one model coalesce into exactly one primary
// load. When it is ready, exactly one caller is served by the primary and the
// other three join a second copy on a different GPU. No third copy starts and
// each process reports its own ServeDone.
func TestFIFO_PlacementFanoutBurstColdSimultaneous(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 3))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	burst := []HandlerReq{reqCh("m"), reqCh("m"), reqCh("m"), reqCh("m")}
	for _, r := range burst {
		s.OnRequest(r)
	}
	if len(f.starts) != 1 || f.starts[0].model != "m" {
		t.Fatalf("burst did not coalesce into one primary load: %+v", f.starts)
	}
	if s.reserved["m"] != 4 {
		t.Fatalf("reserved[m] = %d, want 4", s.reserved["m"])
	}

	completeReplicaLoad(t, s, f, "m")

	if len(f.starts) != 2 {
		t.Fatalf("burst started %d copies, want exactly 2", len(f.starts))
	}
	if f.starts[1].model != replica {
		t.Fatalf("second start is %q, want the replica key", f.starts[1].model)
	}
	if f.starts[0].plan.GPUs[0] == f.starts[1].plan.GPUs[0] {
		t.Fatalf("both copies planned on %v, want different UUIDs", f.starts[0].plan.GPUs)
	}
	if f.served("m") != 1 {
		t.Errorf("primary served %d callers, want exactly 1", f.served("m"))
	}
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 3 {
		t.Fatalf("remaining three callers did not join the second copy: %+v", sw)
	}
	if s.inFlight["m"] != 1 || s.inFlight[replica] != 0 {
		t.Errorf("inFlight primary=%d replica=%d before the second copy is ready, want 1/0", s.inFlight["m"], s.inFlight[replica])
	}

	completeReplicaLoad(t, s, f, replica)
	if f.served(replica) != 3 {
		t.Errorf("second copy served %d callers, want 3", f.served(replica))
	}
	for _, r := range burst {
		if got := len(servedGrantsFor(f, r)); got != 1 {
			t.Errorf("burst caller served %d times, want 1", got)
		}
	}

	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.inFlight["m"] != 0 || s.inFlight[replica] != 3 {
		t.Errorf("primary ServeDone disturbed the replica: primary=%d replica=%d", s.inFlight["m"], s.inFlight[replica])
	}
	for i := 0; i < 3; i++ {
		s.OnServeDone(ServeDoneEvent{ModelID: replica})
	}
	if s.inFlight[replica] != 0 || s.reserved["m"] != 0 {
		t.Errorf("after replica ServeDones inFlight=%d reserved=%d, want 0/0", s.inFlight[replica], s.reserved["m"])
	}

	next := reqCh("m")
	s.OnRequest(next)
	if len(f.starts) != 2 {
		t.Errorf("a later caller started a third copy: %+v", f.starts)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
}

// TestFIFO_PlacementFanoutSingleColdRequest proves one cold caller still starts
// exactly one copy and never a replica.
func TestFIFO_PlacementFanoutSingleColdRequest(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

	only := reqCh("m")
	s.OnRequest(only)
	completeReplicaLoad(t, s, f, "m")

	if len(f.starts) != 1 {
		t.Fatalf("single cold caller started %d copies, want 1", len(f.starts))
	}
	if f.served("m") != 1 {
		t.Errorf("served = %d, want 1", f.served("m"))
	}
	if _, ok := s.placement.residents[ReplicaKey("m")]; ok {
		t.Errorf("a second copy was started for one waiter")
	}
}

// TestFIFO_PlacementFanoutDisabledUnchanged proves MaxReplicas 0 and 1 keep the
// legacy behavior: one copy serves the whole burst.
func TestFIFO_PlacementFanoutDisabledUnchanged(t *testing.T) {
	for _, maxReplicas := range []int{0, 1} {
		t.Run(fmt.Sprintf("maxReplicas=%d", maxReplicas), func(t *testing.T) {
			now := placementNow
			f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
			s, _ := newReplicaFIFO(t, f,
				map[string]PlacementModel{"m": replicaModel(10*placementGiB, maxReplicas)}, nil, 10)

			for i := 0; i < 4; i++ {
				s.OnRequest(reqCh("m"))
			}
			completeReplicaLoad(t, s, f, "m")

			if len(f.starts) != 1 {
				t.Fatalf("non-fanout model started %d copies, want 1", len(f.starts))
			}
			if f.served("m") != 4 {
				t.Errorf("served = %d on the primary, want 4", f.served("m"))
			}
			if _, ok := s.placement.residents[ReplicaKey("m")]; ok {
				t.Errorf("replica started without opting in")
			}
		})
	}
}

// TestFIFO_PlacementFanoutNoSpareGPU proves the burst stays on the primary when
// there is no second empty, inactive, direct-fit GPU.
func TestFIFO_PlacementFanoutNoSpareGPU(t *testing.T) {
	now := placementNow
	burstAndComplete := func(t *testing.T, f *fakePlacementEffects, s *FIFO, baseline int) {
		t.Helper()
		for i := 0; i < 4; i++ {
			s.OnRequest(reqCh("m"))
		}
		completeReplicaLoad(t, s, f, "m")
		if len(f.starts) != baseline+1 {
			t.Errorf("started %d copies without a spare GPU, want %d: %+v", len(f.starts)-baseline, 1, f.starts)
		}
		if f.served("m") != 4 {
			t.Errorf("burst served %d callers on the primary, want 4", f.served("m"))
		}
	}

	t.Run("single GPU", func(t *testing.T) {
		f := newFakePlacementEffects(fifoReplicaGPUs(now, 1))
		s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
		burstAndComplete(t, f, s, 0)
	})

	t.Run("second GPU occupied", func(t *testing.T) {
		f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{
			"m":     replicaModel(10*placementGiB, 2),
			"other": replicaModel(5*placementGiB, 0),
		}, nil, 10)
		f.gpus[0].Active = true
		s.OnRequest(reqCh("other"))
		f.gpus[0].Active = false
		completeReplicaLoad(t, s, f, "other")
		if f.starts[0].plan.GPUs[0] != "gpu-1" {
			t.Fatalf("other model not placed on gpu-1: %+v", f.starts[0])
		}
		burstAndComplete(t, f, s, 1)
	})

	t.Run("second GPU active", func(t *testing.T) {
		gpus := fifoReplicaGPUs(now, 2)
		gpus[1].Active = true
		f := newFakePlacementEffects(gpus)
		s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
		burstAndComplete(t, f, s, 0)
	})
}

// TestFIFO_PlacementFanoutStaleOrPressure proves a stale utilization sample or
// invalid (negative) pressure on the spare GPU blocks the fanout while the
// burst is still served by the primary.
func TestFIFO_PlacementFanoutStaleOrPressure(t *testing.T) {
	t.Run("stale spare utilization", func(t *testing.T) {
		now := placementNow
		gpus := fifoReplicaGPUs(now, 2)
		gpus[1].Utilization = Utilization{Percent: 0, SampledAt: now.Add(-time.Hour), Valid: true}
		f := newFakePlacementEffects(gpus)
		s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

		for i := 0; i < 2; i++ {
			s.OnRequest(reqCh("m"))
		}
		completeReplicaLoad(t, s, f, "m")
		if len(f.starts) != 1 {
			t.Fatalf("fanout started with a stale utilization sample: %+v", f.starts)
		}
		if f.served("m") != 2 {
			t.Errorf("burst served %d callers on the primary, want 2", f.served("m"))
		}
	})

	t.Run("negative pressure", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
		s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

		for i := 0; i < 2; i++ {
			s.OnRequest(reqCh("m"))
		}
		f.gpus[1].External = 30 * placementGiB
		completeReplicaLoad(t, s, f, "m")
		if len(f.starts) != 1 {
			t.Fatalf("fanout started under negative pressure: %+v", f.starts)
		}
		if f.served("m") != 2 {
			t.Errorf("burst served %d callers on the primary, want 2", f.served("m"))
		}
	})
}

// TestFIFO_PlacementFanoutSecondaryConcurrencyBound proves the second copy
// takes only its per-process limit of waiters; the excess waits in the queue
// and is granted as slots free. Extra waiters are seeded on the primary load
// because a coalesced burst is already capped at that limit.
func TestFIFO_PlacementFanoutSecondaryConcurrencyBound(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 2)
	replica := ReplicaKey("m")

	first := reqCh("m")
	s.OnRequest(first)
	var extra []HandlerReq
	for i := 0; i < 4; i++ {
		r := reqCh("m")
		extra = append(extra, r)
		s.active["m"].waiters = append(s.active["m"].waiters, r)
		s.reserved["m"]++
	}
	completeReplicaLoad(t, s, f, "m")

	if len(f.starts) != 2 {
		t.Fatalf("burst started %d copies, want 2", len(f.starts))
	}
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 2 {
		t.Fatalf("second copy waiters = %+v, want its limit 2", sw)
	}
	if len(s.queued) != 2 {
		t.Fatalf("queue holds %d excess callers, want 2", len(s.queued))
	}
	if s.reserved["m"] != 5 {
		t.Errorf("reserved[m] = %d, want 5", s.reserved["m"])
	}

	completeReplicaLoad(t, s, f, replica)
	if f.served(replica) != 2 {
		t.Errorf("second copy served %d, want 2", f.served(replica))
	}
	if f.served("m") != 2 {
		t.Errorf("primary served %d, want its first caller plus one drained", f.served("m"))
	}
	if len(s.queued) != 1 {
		t.Errorf("queue holds %d after the free primary slot, want 1", len(s.queued))
	}

	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: replica})
	s.OnServeDone(ServeDoneEvent{ModelID: replica})
	if len(s.queued) != 0 {
		t.Fatalf("excess caller never served: %v", s.queued)
	}
	for _, r := range append([]HandlerReq{first}, extra...) {
		if got := len(servedGrantsFor(f, r)); got != 1 {
			t.Errorf("caller served %d times, want 1", got)
		}
	}
}

// TestFIFO_PlacementFanoutQueryWhileSecondaryLoading proves a caller arriving
// while the second copy loads still uses the primary while it has capacity.
func TestFIFO_PlacementFanoutQueryWhileSecondaryLoading(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	for i := 0; i < 4; i++ {
		s.OnRequest(reqCh("m"))
	}
	completeReplicaLoad(t, s, f, "m")
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 3 {
		t.Fatalf("second copy waiters = %+v, want 3", sw)
	}

	e := reqCh("m")
	s.OnRequest(e)
	latest := lastGrant(t, f)
	if latest.err != nil || latest.model != "m" || latest.req.Respond != e.Respond {
		t.Fatalf("caller during second load not served by the primary: %+v", latest)
	}
	if s.inFlight["m"] != 2 || s.inFlight[replica] != 0 {
		t.Errorf("inFlight primary=%d replica=%d, want 2/0", s.inFlight["m"], s.inFlight[replica])
	}

	s.OnRequest(reqCh("m"))
	if len(f.starts) != 2 {
		t.Errorf("a third copy started: %+v", f.starts)
	}
}

// TestFIFO_PlacementFanoutAliasContextsPreserved proves every fanned-out grant
// carries its own original request context.
func TestFIFO_PlacementFanoutAliasContextsPreserved(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)},
		map[string]string{"alias-a": "m", "alias-b": "m", "alias-c": "m"}, 10)

	callers := []struct{ alias, caller string }{{"alias-a", "A"}, {"alias-b", "B"}, {"alias-c", "C"}}
	byResponder := make(map[chan HandlerResp]string, len(callers))
	for _, c := range callers {
		r := reqChWithCtx(c.alias, replicaContext(c.caller))
		byResponder[r.Respond] = c.caller
		s.OnRequest(r)
	}
	completeReplicaLoad(t, s, f, "m")
	completeReplicaLoad(t, s, f, ReplicaKey("m"))

	seen := make(map[string]int, len(callers))
	for _, grant := range f.grants {
		if grant.err != nil || !grant.serve {
			continue
		}
		data, ok := swaputil.ReadContext(grant.req.Ctx)
		if !ok || data.ModelID != "m" {
			t.Errorf("grant lost its context: %+v", data)
			continue
		}
		want := byResponder[grant.req.Respond]
		if data.Metadata["caller"] != want {
			t.Errorf("caller context = %q, want %q", data.Metadata["caller"], want)
		}
		seen[want]++
	}
	for _, c := range callers {
		if seen[c.caller] != 1 {
			t.Errorf("caller %s served %d times, want 1", c.caller, seen[c.caller])
		}
	}
}

// TestFIFO_PlacementFanoutNoBypass proves a burst waiting on the primary is not
// fanned out ahead of older queued demand: the older caller gets the second
// copy and the newer burst caller stays queued.
func TestFIFO_PlacementFanoutNoBypass(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 2)
	replica := ReplicaKey("m")

	older := reqCh("m")
	s.queued = append(s.queued, older)
	s.reserved["m"]++

	first := reqCh("m")
	second := reqCh("m")
	s.OnRequest(first)
	s.OnRequest(second)
	if len(f.starts) != 1 {
		t.Fatalf("burst waiters did not coalesce onto the primary: %+v", f.starts)
	}

	completeReplicaLoad(t, s, f, "m")

	if len(f.starts) != 2 || f.starts[1].model != replica {
		t.Fatalf("older demand did not receive the second copy: %+v", f.starts)
	}
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 1 || sw.waiters[0].Respond != older.Respond {
		t.Fatalf("second copy was handed to newer demand: %+v", sw)
	}
	if len(s.queued) != 0 {
		t.Errorf("queue not drained to the older caller: %v", s.queued)
	}
	if f.served("m") != 2 {
		t.Errorf("primary served %d burst callers, want 2", f.served("m"))
	}
}

// TestFIFO_PlacementFanoutMaxCopiesPresent proves a primary reload never fans
// out when the second copy is already resident.
func TestFIFO_PlacementFanoutMaxCopiesPresent(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, _ := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)
	replica := ReplicaKey("m")

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")
	b := reqCh("m")
	s.OnRequest(b)
	completeReplicaLoad(t, s, f, replica)

	// The primary process stops while the second copy keeps its resident, so
	// the next request reloads the primary even though a copy already exists.
	f.setState("m", process.StateStopped)
	c := reqCh("m")
	s.OnRequest(c)
	sw := s.active["m"]
	if sw == nil {
		t.Fatalf("primary did not reload after its process stopped: %+v", f.starts)
	}
	d := reqCh("m")
	sw.waiters = append(sw.waiters, d)
	s.reserved["m"]++

	completeReplicaLoad(t, s, f, "m")
	if len(f.starts) != 3 {
		t.Errorf("started a third process while two copies were present: %+v", f.starts)
	}
	if len(s.active) != 0 {
		t.Errorf("fanout left a load active: %+v", s.active)
	}
}

// TestFIFO_PlacementFanoutCancellationAndDeadline proves a fanned-out waiter
// keeps its admission deadline: cancelling one releases only its slot and the
// others time out with PlacementTimeoutError instead of being served late.
func TestFIFO_PlacementFanoutCancellationAndDeadline(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, clock := newReplicaFIFOWithQueueTimeout(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10, time.Minute)
	replica := ReplicaKey("m")

	r1 := reqCh("m")
	r2 := reqCh("m")
	r3 := reqCh("m")
	r4 := reqCh("m")
	for _, r := range []HandlerReq{r1, r2, r3, r4} {
		s.OnRequest(r)
	}
	completeReplicaLoad(t, s, f, "m")

	deadline, ok := s.placement.deadlines[r4.Respond]
	if !ok {
		t.Fatal("fanned-out waiter lost its deadline")
	}
	if !deadline.at.Equal(placementNow.Add(time.Minute)) {
		t.Errorf("deadline = %v, want the admission deadline %v", deadline.at, placementNow.Add(time.Minute))
	}
	if sw := s.active[replica]; sw == nil || len(sw.waiters) != 3 {
		t.Fatalf("second copy waiters = %+v, want 3", sw)
	}

	s.OnCancel(r3)
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after cancelling one fanout waiter, want 3", s.reserved["m"])
	}

	*clock = clock.Add(2 * time.Minute)
	completeReplicaLoad(t, s, f, replica)

	errorsByResponder := errorResponders(f)
	if errorsByResponder[r2.Respond] != 1 || errorsByResponder[r4.Respond] != 1 || len(errorsByResponder) != 2 {
		t.Errorf("expired waiters did not fail exactly once each: %v", errorsByResponder)
	}
	for _, grant := range f.grants {
		if grant.err == nil {
			continue
		}
		var timeoutErr PlacementTimeoutError
		if !errors.As(grant.err, &timeoutErr) {
			t.Errorf("waiter failed with %v, want PlacementTimeoutError", grant.err)
		}
	}
	if s.reserved["m"] != 1 || s.inFlight["m"] != 1 {
		t.Errorf("primary disturbed: reserved=%d inFlight=%d, want 1/1", s.reserved["m"], s.inFlight["m"])
	}
}
