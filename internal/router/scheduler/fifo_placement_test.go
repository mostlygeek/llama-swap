package scheduler

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// These tests drive the placement FIFO synchronously, like fifo_test.go does
// for legacy FIFO: requests arrive, a load is completed with OnSwapDone, and a
// served request finishes with OnServeDone. The fake Effects records every
// start, grant and cancellation so slot accounting and generations are checked
// directly. There are no sleeps and no real GPU, process or network.

type placementStart struct {
	model      string
	generation uint64
	plan       Decision
}

type placementGrant struct {
	req   HandlerReq
	model string
	serve bool
	err   error
}

type fakePlacementEffects struct {
	states  map[string]process.ProcessState
	serveOK map[string]bool
	gpus    []GPU

	starts       []placementStart
	grants       []placementGrant
	stops        []stopRec
	canceled     map[uint64]bool
	stopConfirms bool
	onStop       func([]string)
}

func newFakePlacementEffects(gpus []GPU) *fakePlacementEffects {
	return &fakePlacementEffects{
		states:   map[string]process.ProcessState{},
		serveOK:  map[string]bool{},
		gpus:     gpus,
		canceled: map[uint64]bool{},
	}
}

func (f *fakePlacementEffects) setState(id string, state process.ProcessState) {
	f.states[id] = state
}

func (f *fakePlacementEffects) ModelState(id string) (process.ProcessState, bool) {
	state, ok := f.states[id]
	return state, ok
}

func (f *fakePlacementEffects) RunningModels() map[string]process.ProcessState {
	out := make(map[string]process.ProcessState)
	for id, state := range f.states {
		if stoppedProcess(state) {
			continue
		}
		out[id] = state
	}
	return out
}

func (f *fakePlacementEffects) StartSwap(modelID string, generation uint64, evict []string) func() {
	return func() { f.canceled[generation] = true }
}

func (f *fakePlacementEffects) StartPlacement(modelID string, generation uint64, plan Decision) func() {
	f.starts = append(f.starts, placementStart{model: modelID, generation: generation, plan: plan})
	return func() { f.canceled[generation] = true }
}

func (f *fakePlacementEffects) GrantError(req HandlerReq, err error) {
	f.grants = append(f.grants, placementGrant{req: req, model: req.Model, err: err})
}

func (f *fakePlacementEffects) GrantServe(req HandlerReq, modelID string) bool {
	serve := true
	if ok, set := f.serveOK[modelID]; set {
		serve = ok
	}
	f.grants = append(f.grants, placementGrant{req: req, model: modelID, serve: serve})
	return serve
}

func (f *fakePlacementEffects) StopProcesses(timeout time.Duration, ids []string) {
	if f.onStop != nil {
		f.onStop(ids)
	}
	f.stops = append(f.stops, stopRec{timeout: timeout, ids: ids})
	if f.stopConfirms {
		for _, id := range ids {
			f.states[id] = process.StateStopped
		}
	}
}

func (f *fakePlacementEffects) done(model string, err error) SwapDone {
	for i := len(f.starts) - 1; i >= 0; i-- {
		if start := f.starts[i]; start.model == model {
			return SwapDone{ModelID: model, Generation: start.generation, Err: err}
		}
	}
	panic("no placement load started for " + model)
}

func (f *fakePlacementEffects) servedGrants(model string) []placementGrant {
	var out []placementGrant
	for _, grant := range f.grants {
		if grant.err == nil && grant.serve && grant.model == model {
			out = append(out, grant)
		}
	}
	return out
}

func (f *fakePlacementEffects) served(model string) int {
	return len(f.servedGrants(model))
}

func (f *fakePlacementEffects) errored(model string) int {
	n := 0
	for _, grant := range f.grants {
		if grant.err != nil && (model == "" || grant.model == model) {
			n++
		}
	}
	return n
}

func placementModel(single int64) PlacementModel {
	return PlacementModel{Request: Request{Signature: placementSignature(), Single: single}}
}

func placementFreshGPUs(now time.Time) []GPU {
	gpus := placementGPUs()
	for i := range gpus {
		gpus[i].Utilization = Utilization{Percent: 0, SampledAt: now.Add(-time.Second), Valid: true}
		gpus[i].Active = false
	}
	return gpus
}

func placementConfig(f *fakePlacementEffects, now *time.Time, models map[string]PlacementModel) PlacementConfig {
	return PlacementConfig{
		Models: models,
		Clock:  func() time.Time { return *now },
		GPUs:   func() []GPU { return f.gpus },
	}
}

func newPlacementFIFO(t *testing.T, cfg PlacementConfig, effects *fakePlacementEffects) *FIFO {
	t.Helper()
	s := NewFIFO("placement-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, effects)
	if err := s.EnablePlacement(cfg); err != nil {
		t.Fatalf("EnablePlacement: %v", err)
	}
	return s
}

func TestFIFO_PlacementSerialLoadsWaitBeforeEvictionExceptSmallModels(t *testing.T) {
	for _, tc := range []struct {
		name      string
		single    int64
		split     []int64
		wantStart bool
	}{
		{name: "large queued", single: 3 * placementGiB},
		{name: "small bypass", single: 2 * placementGiB, wantStart: true},
		{name: "split sum exceeds threshold", single: placementGiB, split: []int64{placementGiB, 2 * placementGiB}},
		{name: "split sum at threshold bypasses", single: 4 * placementGiB, split: []int64{placementGiB, placementGiB}, wantStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := placementNow
			gpuCount := 1
			if tc.split != nil {
				gpuCount = 2
			}
			f := newFakePlacementEffects(placementFreshGPUs(now)[:gpuCount])
			next := placementModel(tc.single)
			if tc.split != nil {
				next.Request = Request{LogicalID: "next", Signature: placementSignature(), Single: tc.single, Split: tc.split}
				next.Policy = PlacementPolicy{Mode: "split", GPUs: []string{"gpu-0", "gpu-1"}}
			}
			cfg := placementConfig(f, &now, map[string]PlacementModel{
				"active": placementModel(4 * placementGiB),
				"next":   next,
			})
			s := NewFIFO("placement-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{SerialLoads: true}, nil, f)
			if err := s.EnablePlacement(cfg); err != nil {
				t.Fatalf("EnablePlacement: %v", err)
			}
			s.OnRequest(req("active"))
			s.OnRequest(req("next"))
			startedNext := false
			for _, start := range f.starts {
				startedNext = startedNext || start.model == "next"
			}
			if startedNext != tc.wantStart {
				t.Fatalf("next started=%v, want %v; starts=%v queue=%v stops=%v", startedNext, tc.wantStart, f.starts, s.queued, f.stops)
			}
			if !tc.wantStart && len(f.stops) != 0 {
				t.Fatalf("large model evicted before serial wait: stops=%v", f.stops)
			}
		})
	}
}

func assertGPU(t *testing.T, start placementStart, want string) {
	t.Helper()
	if !reflect.DeepEqual(start.plan.GPUs, []string{want}) {
		t.Errorf("load %s planned GPUs %v, want [%s]", start.model, start.plan.GPUs, want)
	}
}

// T01: two simultaneous requests to one unloaded logical ID produce one
// reservation, one load and two served callers — never a duplicate process.
func TestFIFO_PlacementCoalescingLoad_T01(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)
	s.OnRequest(req("m"))
	s.OnRequest(req("m"))

	if len(f.starts) != 1 || f.starts[0].model != "m" {
		t.Fatalf("got %d starts, want exactly one load of m", len(f.starts))
	}
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d, want 2", s.reserved["m"])
	}
	if f.served("m") != 0 {
		t.Errorf("served before load completion = %d, want 0", f.served("m"))
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 2 {
		t.Errorf("served after completion = %d, want 2", f.served("m"))
	}
	if s.inFlight["m"] != 2 || s.reserved["m"] != 2 {
		t.Errorf("inFlight=%d reserved=%d, want 2/2", s.inFlight["m"], s.reserved["m"])
	}
	if len(s.active) != 0 {
		t.Errorf("%d swaps still active after completion", len(s.active))
	}

	now = now.Add(2 * time.Minute)
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.inFlight["m"] != 0 || s.reserved["m"] != 0 {
		t.Errorf("inFlight=%d reserved=%d after both requests finished, want 0/0", s.inFlight["m"], s.reserved["m"])
	}
	if resident := s.placement.residents["m"]; resident == nil || !resident.lastActive.Equal(now) {
		t.Errorf("last activity not updated at request completion: %+v", resident)
	}
}

func TestFIFO_PlacementReadyInstanceDispatchIgnoresExternalPressure(t *testing.T) {
	for _, maxReplicas := range []int{0, 2} {
		t.Run(fmt.Sprintf("max replicas %d", maxReplicas), func(t *testing.T) {
			now := placementNow
			f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
			model := placementModel(10 * placementGiB)
			model.MaxReplicas = maxReplicas
			cfg := placementConfig(f, &now, map[string]PlacementModel{"m": model})
			s := NewFIFO("placement-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, map[string]config.ModelConfig{
				"m": {ConcurrencyLimit: 16},
			}, f)
			if err := s.EnablePlacement(cfg); err != nil {
				t.Fatalf("EnablePlacement: %v", err)
			}

			s.OnRequest(reqCh("m"))
			f.setState("m", process.StateReady)
			s.OnSwapDone(f.done("m", nil))
			s.OnServeDone(ServeDoneEvent{ModelID: "m"})
			before := f.served("m")

			f.gpus[0].External = f.gpus[0].Capacity
			for range 16 {
				s.OnRequest(reqCh("m"))
			}

			if got := f.served("m") - before; got != 16 {
				t.Fatalf("dispatched %d of 16 requests; queue=%d grants=%d", got, len(s.queued), len(f.grants))
			}
			if len(f.starts) != 1 || len(s.queued) != 0 || s.inFlight["m"] != 16 {
				t.Fatalf("ready requests depended on free GPU accounting: starts=%d queued=%d inFlight=%d", len(f.starts), len(s.queued), s.inFlight["m"])
			}
			status, err := s.PlacementStatus()
			if err != nil {
				t.Fatalf("PlacementStatus: %v", err)
			}
			if *status.GPUs[0].Effective < 0 {
				t.Fatalf("effective GPU capacity is negative: %d", *status.GPUs[0].Effective)
			}
		})
	}
}

// T02: two aliases of one canonical ID coalesce into a single process, and
// each waiter is served with its own HandlerReq (context and reply channel).
func TestFIFO_PlacementAliases_T02(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	cfg.Aliases = map[string]string{"alias-a": "m", "alias-b": "m"}
	s := newPlacementFIFO(t, cfg, f)

	firstCtx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m", "alias": "alias-a"}})
	secondCtx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m", "alias": "alias-b"}})
	first := reqChWithCtx("alias-a", firstCtx)
	second := reqChWithCtx("alias-b", secondCtx)
	s.OnRequest(first)
	s.OnRequest(second)

	if len(f.starts) != 1 || f.starts[0].model != "m" {
		t.Fatalf("got %d starts, want one load of canonical m", len(f.starts))
	}
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d, want 2 across aliases", s.reserved["m"])
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	grants := f.servedGrants("m")
	if len(grants) != 2 {
		t.Fatalf("got %d serve grants, want 2", len(grants))
	}
	replies := map[chan HandlerResp]bool{}
	for _, grant := range grants {
		replies[grant.req.Respond] = true
	}
	if !replies[first.Respond] || !replies[second.Respond] {
		t.Errorf("aliases did not keep their individual reply contexts: %v", replies)
	}
	wantAlias := map[chan HandlerResp]string{first.Respond: "alias-a", second.Respond: "alias-b"}
	for _, grant := range grants {
		data, ok := swaputil.ReadContext(grant.req.Ctx)
		if !ok || data.ModelID != "m" {
			t.Errorf("alias %q context missing ModelID or model mismatch", wantAlias[grant.req.Respond])
			continue
		}
		if got := data.Metadata["alias"]; got != wantAlias[grant.req.Respond] {
			t.Errorf("alias metadata = %q, want %q (contexts not preserved per request)", got, wantAlias[grant.req.Respond])
		}
	}
	if len(f.starts) != 1 {
		t.Errorf("aliases created %d processes, want 1", len(f.starts))
	}
}

// T03: second request while first is loading gets served by joining the in-flight
// swap, not by starting a new load. This tests that a request arriving during
// loading can still be served, using 20 GiB usable GPU capacity.
func TestFIFO_PlacementSecondRequestWhileLoading_T03(t *testing.T) {
	now := placementNow
	gpus := []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
		{UUID: "gpu-1", Rank: 1, Capacity: 24 * placementGiB, Margin: 1 * placementGiB},
	}

	f := newFakePlacementEffects(gpus)
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	// First request starts a load (not ready yet).
	first := reqCh("m")
	s.OnRequest(first)

	// While the first is loading, a second request arrives.
	// It should join the in-flight swap rather than start a new one.
	second := reqCh("m")
	s.OnRequest(second)

	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1 (second request joins in-flight)", len(f.starts))
	}
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d, want 2", s.reserved["m"])
	}

	// Complete the load.
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	// Both requests should be served.
	if f.served("m") != 2 {
		t.Errorf("served(m)=%d want 2 (both served after swap completion)", f.served("m"))
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m]=%d want 0 after both served", s.inFlight["m"])
	}
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m]=%d want 0 after both served", s.reserved["m"])
	}
}

// reqChWithCtx creates a HandlerReq with the given model and context.
func reqChWithCtx(model string, ctx context.Context) HandlerReq {
	r := req(model)
	r.Ctx = ctx
	r.Respond = make(chan HandlerResp, 1)
	return r
}

// T03: one GPU has 20 GiB available and two distinct 18 GiB models. The second
// request arrives before the first swap completes, so it must not start: the
// in-flight load keeps its committed capacity and eviction is deferred. The GPU
// snapshot callback result is left untouched.
func TestFIFO_PlacementLastVRAM_T03(t *testing.T) {
	now := placementNow
	gpus := []GPU{
		{UUID: "gpu-0", Rank: 0, Capacity: 21 * placementGiB, Margin: 1 * placementGiB},
	}
	f := newFakePlacementEffects(gpus)
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(18 * placementGiB),
		"b": placementModel(18 * placementGiB),
	})
	s := newPlacementFIFO(t, cfg, f)
	f.setState("a", process.StateStopped)
	f.setState("b", process.StateStopped)
	before := append([]GPU(nil), f.gpus...)

	advisory := s.Evictions([]string{"a", "b"})
	if len(advisory) != 2 {
		t.Fatalf("advisory covers %d targets, want 2", len(advisory))
	}
	for id, eviction := range advisory {
		if len(eviction.Models) != 0 {
			t.Errorf("advisory for %s evicts %v before any load", id, eviction.Models)
		}
	}
	if len(f.starts) != 0 || len(f.grants) != 0 {
		t.Fatalf("Evictions caused side effects: starts=%d grants=%d", len(f.starts), len(f.grants))
	}

	s.OnRequest(req("a"))
	if len(f.starts) != 1 || f.starts[0].model != "a" {
		t.Fatalf("expected one load of a, got %+v", f.starts)
	}

	// Arrives before a's swap completes: only 2 GiB are free and a is
	// committed, so b must not start.
	s.OnRequest(req("b"))
	if len(f.starts) != 1 {
		t.Fatalf("b started a second load before a completed with only %d GiB free", (21 - 1 - 18))
	}
	if len(s.queued) != 1 || s.queued[0].Model != "b" {
		t.Errorf("b should be queued while eviction is deferred, queue=%v", s.queued)
	}
	if !reflect.DeepEqual(f.gpus, before) {
		t.Errorf("placement mutated the GPU snapshot: %+v", f.gpus)
	}
}

// T04: Evictions is advisory only. Admission recomputes the plan in the same
// serialized cycle, so a freshly committed load sends the next model to the
// other GPU instead of following the earlier snapshot.
func TestFIFO_PlacementAdvisoryRecompute_T04(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(18 * placementGiB),
		"b": placementModel(18 * placementGiB),
	})
	s := newPlacementFIFO(t, cfg, f)
	f.setState("a", process.StateStopped)
	f.setState("b", process.StateStopped)

	advisory := s.Evictions([]string{"b"})
	if eviction := advisory["b"]; len(eviction.Models) != 0 {
		t.Errorf("advisory unexpectedly plans evictions %v", eviction.Models)
	}
	if len(f.starts) != 0 {
		t.Fatalf("advisory started a load")
	}

	s.OnRequest(req("a"))
	if len(f.starts) != 1 {
		t.Fatalf("expected one load of a")
	}
	assertGPU(t, f.starts[0], "gpu-0")

	s.OnRequest(req("b"))
	if len(f.starts) != 2 {
		t.Fatalf("expected b to be placed directly on the free GPU")
	}
	assertGPU(t, f.starts[1], "gpu-1")
	if len(s.queued) != 0 {
		t.Errorf("unexpected queue: %v", s.queued)
	}
}

// T05: direct placement follows idle-then-load-then-rank preference (D01/D04/D05).
func TestFIFO_PlacementLoadByGPU_T05(t *testing.T) {
	now := placementNow
	tests := []struct {
		name    string
		active0 bool
		active1 bool
		wantGPU string
	}{
		{"gpu0 busy, gpu1 idle", true, false, "gpu-1"},
		{"gpu1 busy, gpu0 idle", false, true, "gpu-0"},
		{"tie favors gpu0", false, false, "gpu-0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gpus := placementFreshGPUs(now)
			gpus[0].Active = tc.active0
			gpus[1].Active = tc.active1
			f := newFakePlacementEffects(gpus)
			cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
			s := newPlacementFIFO(t, cfg, f)

			s.OnRequest(req("m"))
			if len(f.starts) != 1 {
				t.Fatalf("got %d starts, want 1", len(f.starts))
			}
			assertGPU(t, f.starts[0], tc.wantGPU)
		})
	}
}

// T10: cancelling a shared waiter releases only its slot; the remaining
// waiter is still served and accounting returns to zero when it finishes.
func TestFIFO_PlacementCancelSharedWaiter_T10(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	first := reqCh("m")
	second := reqCh("m")
	s.OnRequest(first)
	s.OnRequest(second)
	s.OnCancel(second)

	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after cancelling one waiter, want 1", s.reserved["m"])
	}
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	grants := f.servedGrants("m")
	if len(grants) != 1 || grants[0].req.Respond != first.Respond {
		t.Errorf("cancelled waiter was granted or live waiter lost: %+v", grants)
	}
	if s.inFlight["m"] != 1 || s.reserved["m"] != 1 {
		t.Errorf("inFlight=%d reserved=%d, want 1/1", s.inFlight["m"], s.reserved["m"])
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.inFlight["m"] != 0 || s.reserved["m"] != 0 {
		t.Errorf("inFlight=%d reserved=%d after completion, want 0/0", s.inFlight["m"], s.reserved["m"])
	}
}

// T10: cancelling the last waiter leaves the load and its reservation tracked
// until completion; no grant is made to the departed caller.
func TestFIFO_PlacementCancelLastWaiter_T10(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	only := reqCh("m")
	s.OnRequest(only)
	generation := f.starts[0].generation
	s.OnCancel(only)

	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after cancellation, want 0", s.reserved["m"])
	}
	if sw, ok := s.active["m"]; !ok || len(sw.waiters) != 0 {
		t.Errorf("last load not kept tracked until completion: %+v", sw)
	}
	if resident := s.placement.residents["m"]; resident == nil || !resident.committed {
		t.Errorf("cancelled load's capacity not counted until completion: %+v", resident)
	}
	if f.canceled[generation] {
		t.Errorf("load canceled before completion")
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if len(f.grants) != 0 {
		t.Errorf("granted a cancelled caller: %+v", f.grants)
	}
	if len(s.active) != 0 {
		t.Errorf("active swaps leaked after completion: %v", s.active)
	}
	if resident := s.placement.residents["m"]; resident == nil || resident.committed {
		t.Errorf("last load should be tracked ready after completion: %+v", resident)
	}
	if !f.canceled[generation] {
		t.Errorf("cancellation barrier not invoked at completion")
	}
}

// T14: a late result for a cancelled generation must not release the newer
// load's reservation, grant its waiters or alter its resident.
func TestFIFO_PlacementStaleSwapDone_T14(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)
	f.setState("m", process.StateStopped)

	s.OnRequest(req("m"))
	first := f.starts[0].generation
	s.OnUnload([]string{"m"}, time.Second)
	if !f.canceled[first] {
		t.Errorf("unload did not cancel generation %d", first)
	}
	if len(s.active) != 0 {
		t.Errorf("unload left active swaps: %v", s.active)
	}
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("unload left resident m tracked")
	}
	if f.errored("m") != 1 {
		t.Errorf("unload should error the in-flight waiter")
	}

	s.OnRequest(req("m"))
	second := f.starts[1].generation
	if second <= first {
		t.Errorf("generation did not advance: %d -> %d", first, second)
	}

	s.OnSwapDone(SwapDone{ModelID: "m", Generation: first, Err: nil})
	if sw, ok := s.active["m"]; !ok || sw.generation != second {
		t.Fatalf("stale result disturbed the live swap: %+v", sw)
	}
	if f.served("m") != 0 {
		t.Errorf("stale result granted the new waiters")
	}
	if resident := s.placement.residents["m"]; resident == nil || !resident.committed || resident.generation != second {
		t.Errorf("stale result released the new reservation: %+v", resident)
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: second, Err: nil})
	if f.served("m") != 1 {
		t.Errorf("matching result should serve the waiter, got %d", f.served("m"))
	}
}

func TestFIFO_PlacementFailedSingleLoadRetriesOnOtherGPU_T09(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	req := reqCh("m")
	s.OnRequest(req)
	if len(f.starts) != 1 {
		t.Fatalf("initial starts = %d, want one", len(f.starts))
	}
	first := f.starts[0]
	assertGPU(t, first, "gpu-0")
	if s.reserved["m"] != 1 {
		t.Fatalf("initial logical reservation = %d, want 1", s.reserved["m"])
	}

	f.setState("m", process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: first.model, Generation: first.generation, Err: fmt.Errorf("GPU 0 startup failed")})

	if len(f.starts) != 2 {
		t.Fatalf("starts after confirmed failure = %d, want one alternate-GPU retry: %+v", len(f.starts), f.starts)
	}
	second := f.starts[1]
	assertGPU(t, second, "gpu-1")
	if second.generation <= first.generation {
		t.Fatalf("retry generation %d must follow failed generation %d", second.generation, first.generation)
	}
	if s.reserved["m"] != 1 || f.errored("m") != 0 || f.served("m") != 0 {
		t.Fatalf("retry changed the waiter's slot or completed it early: reserved=%v grants=%+v", s.reserved, f.grants)
	}
	resident := s.placement.residents["m"]
	if resident == nil || resident.vector[0] != 0 || resident.vector[1] != 10*placementGiB || !resident.committed {
		t.Fatalf("retry resident does not charge only GPU1: %+v", resident)
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: second.model, Generation: second.generation})
	if f.served("m") != 1 || f.errored("m") != 0 {
		t.Fatalf("alternate load did not serve the original waiter: %+v", f.grants)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Fatalf("completed retry leaked accounting: reserved=%v inFlight=%v", s.reserved, s.inFlight)
	}
}

func TestFIFO_PlacementRuntimeCapacityFailureReplansWithExternalPressure_T18(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	req := reqCh("m")
	s.OnRequest(req)
	if len(f.starts) != 1 || s.reserved["m"] != 1 {
		t.Fatalf("initial plan did not reserve one load slot: starts=%+v reserved=%v", f.starts, s.reserved)
	}
	first := f.starts[0]
	assertGPU(t, first, "gpu-0")

	// GPU 0 becomes occupied by an external process after planning but before
	// startup settles. The confirmed failure must release its VRAM reservation
	// once, then replan the original waiter against the new snapshot.
	f.gpus[0].External = 20 * placementGiB
	f.setState(first.model, process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: first.model, Generation: first.generation, Err: fmt.Errorf("capacity changed after plan")})

	if len(f.starts) != 2 || s.reserved["m"] != 1 || f.errored("m") != 0 {
		t.Fatalf("waiter/reservation changed during retry: starts=%+v reserved=%v grants=%+v", f.starts, s.reserved, f.grants)
	}
	second := f.starts[1]
	assertGPU(t, second, "gpu-1")
	if resident := s.placement.residents[second.model]; resident == nil || resident.vector[0] != 0 || resident.vector[1] != 10*placementGiB {
		t.Fatalf("stale failed allocation remained charged or retry plan is wrong: %+v", s.placement.residents)
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		t.Fatal("runtime placement snapshot became invalid")
	}
	used, available := placementResources(snapshot)
	if used[0] != 0 || available[0] < 0 || used[1] != 10*placementGiB || available[1] < 0 {
		t.Fatalf("runtime replan accounting invalid: used=%v available=%v", used, available)
	}

	f.setState(second.model, process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: second.model, Generation: second.generation})
	if f.served("m") != 1 || s.reserved["m"] != 1 {
		t.Fatalf("retry did not serve exactly once with its request slot retained: grants=%+v reserved=%v", f.grants, s.reserved)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: second.model})
	if s.reserved["m"] != 0 || s.inFlight[second.model] != 0 {
		t.Fatalf("completion released request accounting incorrectly: reserved=%v inFlight=%v", s.reserved, s.inFlight)
	}
}

func TestFIFO_PlacementFailedSingleLoadRetriesAtMostOnce_T09(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	first := f.starts[0]
	f.setState(first.model, process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: first.model, Generation: first.generation, Err: fmt.Errorf("GPU 0 startup failed")})
	if len(f.starts) != 2 {
		t.Fatalf("confirmed failure did not start exactly one retry: %+v", f.starts)
	}
	second := f.starts[1]
	f.setState(second.model, process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: second.model, Generation: second.generation, Err: fmt.Errorf("GPU 1 startup failed")})

	if len(f.starts) != 2 {
		t.Fatalf("failure of retry started another process: %+v", f.starts)
	}
	if f.errored("m") != 1 || f.served("m") != 0 {
		t.Fatalf("second failure must resolve waiter once with error: %+v", f.grants)
	}
	if len(s.reserved) != 0 || len(s.placement.residents) != 0 || len(s.active) != 0 {
		t.Fatalf("second failure leaked scheduler state: reserved=%v residents=%v active=%v", s.reserved, s.placement.residents, s.active)
	}
}

func TestFIFO_PlacementFailedSingleLoadDoesNotRetryUnconfirmedExit_T09(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	start := f.starts[0]
	f.setState(start.model, process.StateStopping)
	s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation, Err: fmt.Errorf("startup cleanup pending")})

	resident := s.placement.residents["m"]
	if len(f.starts) != 1 || resident == nil || !resident.committed && resident.state != InstanceSaturated {
		t.Fatalf("unconfirmed process exit must remain charged and must not retry: starts=%+v resident=%+v", f.starts, resident)
	}
	if f.errored("m") != 1 || len(s.reserved) != 0 {
		t.Fatalf("waiter must fail once without retaining its request slot: grants=%+v reserved=%v", f.grants, s.reserved)
	}
}

func TestFIFO_PlacementEnableValidation(t *testing.T) {
	now := placementNow
	base := func() (PlacementConfig, *FIFO, *fakePlacementEffects) {
		effects := newFakePlacementEffects(placementFreshGPUs(now))
		cfg := placementConfig(effects, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
		s := NewFIFO("placement-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, effects)
		return cfg, s, effects
	}

	t.Run("unaccounted running model", func(t *testing.T) {
		cfg, s, effects := base()
		effects.setState("foreign", process.StateReady)
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for unaccounted running model")
		}
		if s.placement != nil {
			t.Errorf("placement left enabled after rejecting an unaccounted running model")
		}
	})
	t.Run("known canonical already ready", func(t *testing.T) {
		cfg, s, effects := base()
		effects.setState("m", process.StateReady)
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for a preexisting running process without verifiable accounting")
		}
		if s.placement != nil {
			t.Errorf("placement left enabled after rejecting a preexisting running process")
		}
	})
	t.Run("unknown alias target", func(t *testing.T) {
		cfg, s, _ := base()
		cfg.Aliases = map[string]string{"alias": "missing"}
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for alias with unknown canonical ID")
		}
	})
	t.Run("split-only demand is enabled", func(t *testing.T) {
		cfg, s, _ := base()
		cfg.Models["m"] = PlacementModel{Request: Request{
			Signature: placementSignature(),
			Split:     []int64{5 * placementGiB, 5 * placementGiB},
		}}
		if err := s.EnablePlacement(cfg); err != nil {
			t.Errorf("split-only demand should be enabled: %v", err)
		}
	})
	t.Run("split vector length mismatch", func(t *testing.T) {
		cfg, s, _ := base()
		model := cfg.Models["m"]
		model.Request.Split = []int64{5 * placementGiB}
		cfg.Models["m"] = model
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for a split vector that does not match the GPU count")
		}
	})
	t.Run("split vector with one GPU", func(t *testing.T) {
		cfg, s, _ := base()
		model := cfg.Models["m"]
		model.Request.Split = []int64{5 * placementGiB, 0}
		cfg.Models["m"] = model
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for a split vector spanning one GPU")
		}
	})
	t.Run("split vector with negative entry", func(t *testing.T) {
		cfg, s, _ := base()
		model := cfg.Models["m"]
		model.Request.Split = []int64{5 * placementGiB, -1}
		cfg.Models["m"] = model
		if err := s.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error for a negative split entry")
		}
	})
	t.Run("effects without StartPlacement", func(t *testing.T) {
		cfg, _, _ := base()
		legacy := NewFIFO("legacy", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, newFakeEffects())
		if err := legacy.EnablePlacement(cfg); err == nil {
			t.Errorf("expected error when Effects lacks StartPlacement")
		}
	})
	t.Run("legacy FIFO is untouched", func(t *testing.T) {
		_, s, _ := base()
		if s.placement != nil {
			t.Errorf("placement unexpectedly enabled before EnablePlacement")
		}
	})
}

func TestFIFO_PlacementReconcileStoppedResident(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(req("m"))
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.starts) != 1 {
		t.Fatalf("expected one load")
	}

	f.setState("m", process.StateStopped)
	s.OnRequest(req("m"))
	if len(f.starts) != 2 {
		t.Errorf("stopped resident was reused instead of reconciled: %d starts", len(f.starts))
	}
	if resident := s.placement.residents["m"]; resident == nil || !resident.committed {
		t.Errorf("reload not recorded as committed resident: %+v", resident)
	}
}

func TestFIFO_PlacementDoesNotGrantActiveVictim(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	s.active["other"] = &activeSwap{
		placement: &Decision{Victims: []Victim{{Instance: "m", LogicalID: "m"}}},
	}
	if !s.placementVictimizes("m") {
		t.Errorf("resident committed as a victim must block a grant")
	}
	if s.placementVictimizes("unrelated") {
		t.Errorf("unrelated resident wrongly marked as victim")
	}
}

func TestFIFO_PlacementGrantFailureDoesNotStrandSlot(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	f.serveOK["m"] = false
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(req("m"))
	if s.reserved["m"] != 1 {
		t.Errorf("slot should be held while loading, reserved=%d", s.reserved["m"])
	}
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("failed grant stranded counters: reserved=%d inFlight=%d", s.reserved["m"], s.inFlight["m"])
	}
	if f.served("m") != 0 {
		t.Errorf("refused grant counted as served")
	}

	s.OnRequest(req("m"))
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("second refused grant stranded counters: reserved=%d inFlight=%d", s.reserved["m"], s.inFlight["m"])
	}
	if len(f.starts) != 1 {
		t.Errorf("ready resident should be reused, got %d processes", len(f.starts))
	}
}

// Test alias load via canonical, then OnSwapDone error releases reservation
// (no panic, reservation reaches zero, waiters get error via grantError)
func TestFIFO_PlacementAliasLoadError(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	cfg.Aliases = map[string]string{"alias-a": "m"}
	s := newPlacementFIFO(t, cfg, f)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	req := reqChWithCtx("alias-a", ctx)
	s.OnRequest(req)

	// First request admits and starts load; reserved[m] = 1
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after first alias request, want 1", s.reserved["m"])
	}

	// Simulate a failed swap by marking model as stopped and triggering OnSwapDone with error
	f.setState("m", process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: fmt.Errorf("load failed")})

	// After error, reserved should be zero (release happened via grantError -> release(canonical))
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after alias load error, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after alias load error, want 0", s.inFlight["m"])
	}
	// Waiters should have been granted the error
	if len(f.grants) < 1 || f.grants[0].err == nil {
		t.Errorf("alias waiter should have received error grant after load failure")
	}
}

// Test alias unload - admit via alias, OnUnload releases canonical reservation
// (no panic, reservation goes to zero, targets stopped, active swaps cleared)
// Asserts that StopProcesses receives canonical IDs via targetsSet.
func TestFIFO_PlacementAliasUnload(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	cfg.Aliases = map[string]string{"alias-a": "m"}
	s := newPlacementFIFO(t, cfg, f)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	req := reqChWithCtx("alias-a", ctx)
	s.OnRequest(req)

	// Admitted; reserved["m"] = 1
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after alias request, want 1", s.reserved["m"])
	}

	// Unload the model via its alias
	s.OnUnload([]string{"alias-a"}, time.Second)

	// After unload, reserved should be zero (proper canonical release, no panic)
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after alias unload, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after alias unload, want 0", s.inFlight["m"])
	}
	// Resident should be removed
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("resident m still tracked after alias unload")
	}
	// No active swaps should remain
	if len(s.active) != 0 {
		t.Errorf("active swaps remaining after alias unload: %v", s.active)
	}
	// Verify StopProcesses was called with canonical IDs (not raw aliases)
	if len(f.stops) == 0 {
		t.Error("expected StopProcesses to be called for alias unload")
	} else {
		// The first stop should have canonical "m", not "alias-a"
		if f.stops[0].ids[0] != "m" {
			t.Errorf("StopProcesses received alias ID %q, want canonical %q", f.stops[0].ids[0], "m")
		}
	}
}

// Test alias shutdown - admit via alias, OnShutdown releases all reservations
// (no panic, reservation goes to zero, active swaps cleared, residents cleared)
func TestFIFO_PlacementAliasShutdown(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	cfg.Aliases = map[string]string{"alias-a": "m"}
	s := newPlacementFIFO(t, cfg, f)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	req := reqChWithCtx("alias-a", ctx)
	s.OnRequest(req)

	// Admitted; reserved["m"] = 1
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d before shutdown, want 1", s.reserved["m"])
	}

	// Shutdown the scheduler
	s.OnShutdown(fmt.Errorf("shutdown error"))

	// After shutdown, reserved should be zero (proper canonical release, no panic)
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after alias shutdown, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after alias shutdown, want 0", s.inFlight["m"])
	}
	// Active swaps should be cleared
	if len(s.active) != 0 {
		t.Errorf("active swaps not cleared after alias shutdown: %v", s.active)
	}
	// Queued should be nil
	if s.queued != nil {
		t.Errorf("queued not nil after alias shutdown")
	}
	// Residents should be cleared
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("resident m still tracked after alias shutdown")
	}
}

// TestStateStoppingResolvesWaiters proves that when a process is StateStopping
// after a successful swap, every waiter receives a controlled error, the
// canonical slot accounting returns to zero exactly once, and no new load
// starts until the process is confirmed stopped. The resident vector stays
// accounted while stopping so its VRAM cannot be handed out twice.
func TestFIFO_PlacementStateStoppingResolvesWaiters(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	first := reqChWithCtx("m", ctx)
	second := reqChWithCtx("m", ctx)
	s.OnRequest(first)
	s.OnRequest(second)

	if s.reserved["m"] != 2 {
		t.Fatalf("reserved[m] = %d before stopping, want 2", s.reserved["m"])
	}

	// Mark the model as StateStopping (not Stopped, not Ready)
	f.setState("m", process.StateStopping)

	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: nil})

	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after StateStopping, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after StateStopping, want 0", s.inFlight["m"])
	}
	// Every waiter gets exactly one controlled error and no serve grant.
	if f.served("m") != 0 || f.errored("m") != 2 || len(f.grants) != 2 {
		t.Errorf("want two controlled errors and no serve, grants: %+v", f.grants)
	}
	// The resident stays accounted (uncommitted) until the process stops.
	if resident := s.placement.residents["m"]; resident == nil || resident.committed {
		t.Errorf("resident must stay accounted but uncommitted while stopping: %+v", resident)
	}

	blocked := reqCh("m")
	s.OnRequest(blocked)
	if len(f.starts) != 1 {
		t.Fatalf("new load started while process was stopping: %d starts", len(f.starts))
	}
	if len(s.queued) != 1 || s.queued[0].Respond != blocked.Respond {
		t.Errorf("request not blocked while stopping: %v", s.queued)
	}

	f.setState("m", process.StateStopped)
	s.drainQueuePlacement()
	if len(f.starts) != 2 {
		t.Errorf("blocked load did not start after process stopped: %d starts", len(f.starts))
	}
	if len(s.queued) != 0 {
		t.Errorf("queue not drained after stop: %v", s.queued)
	}
}

// TestUnknownStatePreservesResident proves that an unreportable model state is
// never treated as ready: waiters get a controlled error, slots are released
// exactly once, and the resident vector stays accounted (blocking new loads)
// until the process is confirmed stopped.
func TestFIFO_PlacementUnknownStatePreservesResident(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	only := reqCh("m")
	s.OnRequest(only)

	f.states = map[string]process.ProcessState{}
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: nil})

	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("reserved=%d inFlight=%d after unknown state, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
	if f.errored("m") != 1 || f.served("m") != 0 {
		t.Errorf("unknown state must error the waiter without serving: %+v", f.grants)
	}
	if resident := s.placement.residents["m"]; resident == nil {
		t.Fatal("resident vector dropped while state was unknown")
	}

	blocked := reqCh("m")
	s.OnRequest(blocked)
	if len(f.starts) != 1 {
		t.Errorf("load started while model state was unknown")
	}
	if len(s.queued) != 1 {
		t.Errorf("request not blocked while state unknown: %v", s.queued)
	}
}

// TestUnexpectedRunningBlocks proves that a running process without a known
// resident (i.e. no configured model) that appears AFTER placement was enabled
// marks unaccounted and defers new loads instead of guessing vectors or
// overcommitting. A preexisting foreign process is rejected by EnablePlacement
// instead (covered by TestFIFO_PlacementEnableValidation).
func TestFIFO_PlacementUnexpectedRunningBlocks(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	// Configure only model "m" and enable placement first.
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)
	// A running "foreign" process that maps to no canonical ID appears later.
	f.setState("foreign", process.StateReady)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	req := reqChWithCtx("m", ctx)
	s.OnRequest(req)

	// The scheduler should have flagged unaccounted because there's a
	// running process "foreign" with no canonical mapping.
	if !s.placement.unaccounted {
		t.Error("expected unaccounted to be true after unexpected running process")
	}

	// A new request for "m" should be deferred (enqueued) rather than
	// starting a load, because unaccounted blocks admission.
	if len(s.queued) == 0 {
		t.Error("expected queued request after unaccounted, but none found")
	} else if s.queued[0].Model != "m" {
		t.Errorf("expected queued request for model m, got %s", s.queued[0].Model)
	}
	if len(f.starts) != 0 {
		t.Errorf("load started despite unaccounted running process: %+v", f.starts)
	}
}

// TestSwapSuccessStateStoppedGrantsZero proves that when a swap completes
// successfully (Err == nil) but the underlying process is StateStopped, the
// waiter is granted a controlled error (grantError) rather than a serve,
// and the reservation is released to zero. No automatic re-launch.
func TestFIFO_PlacementSwapSuccessStateStoppedGrantsZero(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	ctx := swaputil.SetContext(context.Background(), swaputil.ReqContextData{ModelID: "m", Metadata: map[string]string{"model": "m"}})
	req := reqChWithCtx("m", ctx)
	s.OnRequest(req)

	// Admitted; reserved["m"] = 1
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d before swap, want 1", s.reserved["m"])
	}

	// Mark the model as StateStopped
	f.setState("m", process.StateStopped)

	// OnSwapDone with no error, but process is StateStopped.
	// Per the recheck logic, state != process.StateReady so the waiter
	// should be deferred with grantError, and reservation released.
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: nil})

	// Reservation should be zero (release happened via the recheck path)
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after swap success with StateStopped, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after swap success with StateStopped, want 0", s.inFlight["m"])
	}
	// Waiter should have received grantError (not a serve grant)
	if len(f.grants) < 1 || f.grants[0].err == nil {
		t.Errorf("expected grantError after swap success with StateStopped, got grants: %+v", f.grants)
	}
	// Resident should have been cleaned up (unaccounted set or deleted)
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("resident m should not be tracked after swap success with StateStopped")
	}
}

// TestCancelledWaiterDroppedAtSwapDone proves a disconnected caller is not
// served even when its OnCancel event has not reached the scheduler yet: the
// swap completion drops it and releases its slot exactly once.
func TestFIFO_PlacementCancelledWaiterDroppedAtSwapDone(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	ctx, cancel := context.WithCancel(context.Background())
	dead := reqChWithCtx("m", ctx)
	s.OnRequest(dead)
	if s.reserved["m"] != 1 {
		t.Fatalf("reserved[m] = %d before cancellation, want 1", s.reserved["m"])
	}
	cancel() // deliberately no OnCancel event

	f.setState("m", process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: nil})

	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("reserved=%d inFlight=%d after dropping dead waiter, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
	if f.served("m") != 0 || len(f.grants) != 0 {
		t.Errorf("dead caller was granted: %+v", f.grants)
	}
}

// TestCancelledQueuedRequestDroppedAtDrain proves a cancelled queued request is
// removed when the queue is drained instead of being admitted or starting a
// load, even without an OnCancel event, and that its slot is released once.
func TestFIFO_PlacementCancelledQueuedRequestDroppedAtDrain(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	f.setState("foreign", process.StateReady)
	ctx, cancel := context.WithCancel(context.Background())
	dead := reqChWithCtx("m", ctx)
	s.OnRequest(dead)
	if len(s.queued) != 1 || s.reserved["m"] != 1 {
		t.Fatalf("request not queued while blocked: queue=%d reserved=%d", len(s.queued), s.reserved["m"])
	}

	delete(f.states, "foreign")
	cancel() // deliberately no OnCancel event
	s.drainQueuePlacement()

	if len(f.starts) != 0 {
		t.Errorf("cancelled caller started a load: %+v", f.starts)
	}
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after dropping cancelled queued request, want 0", s.reserved["m"])
	}
	if len(s.queued) != 0 {
		t.Errorf("cancelled request left in queue: %v", s.queued)
	}
}

// TestGPUInventoryFrozenOrder proves the UUID order captured at
// EnablePlacement is authoritative: a reordered callback is normalized, so
// resident vectors keep pointing at the same GPU.
func TestFIFO_PlacementGPUInventoryFrozenOrder(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(18 * placementGiB),
		"b": placementModel(18 * placementGiB),
	})
	s := newPlacementFIFO(t, cfg, f)

	original := append([]GPU(nil), f.gpus...)
	f.gpus = []GPU{original[1], original[0]}

	s.OnRequest(req("a"))
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}
	assertGPU(t, f.starts[0], "gpu-0")
	if vector := f.starts[0].plan.Vector; len(vector) != 2 || vector[0] != 18*placementGiB || vector[1] != 0 {
		t.Errorf("vector %v not aligned to the frozen UUID order", vector)
	}

	f.setState("a", process.StateReady)
	s.OnSwapDone(f.done("a", nil))

	f.gpus = original
	s.OnRequest(req("b"))
	if len(f.starts) != 2 {
		t.Fatalf("got %d starts, want b placed on the other GPU", len(f.starts))
	}
	assertGPU(t, f.starts[1], "gpu-1")
}

// TestGPUInventoryInvalidDefers proves a missing, changed or duplicate GPU ID
// after enable blocks planning: the request is queued and no load starts.
func TestFIFO_PlacementGPUInventoryInvalidDefers(t *testing.T) {
	now := placementNow
	base := placementFreshGPUs(now)
	cases := []struct {
		name string
		gpus []GPU
	}{
		{"missing", []GPU{base[0]}},
		{"changed", []GPU{base[0], {UUID: "gpu-x", Rank: 1, Capacity: 24 * placementGiB, Margin: placementGiB}}},
		{"duplicate", []GPU{base[0], base[0]}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePlacementEffects(append([]GPU(nil), base...))
			cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
			s := newPlacementFIFO(t, cfg, f)
			f.gpus = tc.gpus

			s.OnRequest(req("m"))
			if len(f.starts) != 0 {
				t.Errorf("load started on invalid inventory: %+v", f.starts)
			}
			if len(s.queued) != 1 || s.queued[0].Model != "m" {
				t.Errorf("request not deferred on invalid inventory: %v", s.queued)
			}
			if s.reserved["m"] != 1 {
				t.Errorf("reserved[m] = %d while deferred, want 1", s.reserved["m"])
			}
		})
	}
}

// TestGPUInventoryInvalidNoGrant proves a completed load is not granted when
// the GPU inventory is invalid: the waiter gets a controlled error, its slot
// is released once, and the resident stays accounted.
func TestFIFO_PlacementGPUInventoryInvalidNoGrant(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)})
	s := newPlacementFIFO(t, cfg, f)

	only := reqCh("m")
	s.OnRequest(only)
	f.gpus = f.gpus[:1]
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	if f.served("m") != 0 {
		t.Errorf("granted despite invalid inventory: %+v", f.grants)
	}
	if f.errored("m") != 1 {
		t.Errorf("waiter did not get exactly one controlled error: %+v", f.grants)
	}
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("reserved=%d inFlight=%d after invalid inventory, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
	if _, ok := s.placement.residents["m"]; !ok {
		t.Errorf("resident dropped while inventory was invalid")
	}
}

// placementSplitModel is a split-only logical model: its complete demand is one
// indivisible vector and it has no single-GPU alternative.
func placementSplitModel(vector []int64) PlacementModel {
	return PlacementModel{Request: Request{
		Signature: placementSignature(),
		Split:     append([]int64(nil), vector...),
	}}
}

// placementSplitModelWithSingle adds an optional single-GPU demand, so the
// planner may choose a one-GPU plan before falling back to the split vector.
func placementSplitModelWithSingle(single int64, vector []int64) PlacementModel {
	model := placementSplitModel(vector)
	model.Request.Single = single
	return model
}

// T16 direct half: a split plan commits the entire vector in one serialized
// event and launches exactly one process; a second caller coalesces onto it.
func TestFIFO_PlacementDirectSplitCommitsWholeVector(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	split := []int64{12 * placementGiB, 12 * placementGiB}
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"dual": placementSplitModel(split)}), f)

	s.OnRequest(reqCh("dual"))
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want one complete dual launch", len(f.starts))
	}
	start := f.starts[0]
	if start.model != "dual" || start.plan.Reason != ReasonDirectSplit {
		t.Fatalf("start = %s/%s, want dual/%s", start.model, start.plan.Reason, ReasonDirectSplit)
	}
	if !reflect.DeepEqual(start.plan.GPUs, []string{"gpu-0", "gpu-1"}) {
		t.Errorf("planned GPUs = %v, want both GPUs", start.plan.GPUs)
	}
	if !reflect.DeepEqual(start.plan.Vector, split) {
		t.Errorf("planned vector = %v, want the complete %v", start.plan.Vector, split)
	}
	if len(start.plan.Victims) != 0 {
		t.Errorf("direct split planned victims: %+v", start.plan.Victims)
	}
	resident := s.placement.residents["dual"]
	if resident == nil || !resident.committed || !reflect.DeepEqual(resident.vector, split) {
		t.Fatalf("resident = %+v, want one committed full vector", resident)
	}

	second := reqCh("dual")
	s.OnRequest(second)
	if len(f.starts) != 1 {
		t.Errorf("a second caller started another process: %+v", f.starts)
	}

	f.setState("dual", process.StateReady)
	s.OnSwapDone(f.done("dual", nil))
	if f.served("dual") != 2 {
		t.Errorf("served = %d, want both callers on the one dual instance", f.served("dual"))
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "dual"})
	s.OnServeDone(ServeDoneEvent{ModelID: "dual"})
	if s.inFlight["dual"] != 0 || s.reserved["dual"] != 0 {
		t.Errorf("inFlight=%d reserved=%d after completion, want 0/0", s.inFlight["dual"], s.reserved["dual"])
	}
}

func TestFIFO_PlacementMeasuresSaturatedResidentMemory(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now)[:1])
	model := PlacementModel{Request: Request{LogicalID: "m", Signature: placementSignature(), Single: 10 * placementGiB}}
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": model})
	cfg.InstanceMemory = func() map[string]map[string]int64 {
		return map[string]map[string]int64{"m": {"gpu-0": 18 * placementGiB}}
	}
	s := newPlacementFIFO(t, cfg, f)
	s.placement.residents["m"] = &placementResident{
		key: "m", logicalID: "m", signature: placementSignature(),
		vector: []int64{10 * placementGiB}, state: InstanceReady,
	}
	s.inFlight["m"] = s.limit("m")

	snapshot, ok := s.placementSnapshot()
	if !ok {
		t.Fatal("placement snapshot unavailable")
	}
	if snapshot.Instances[0].State != InstanceSaturated || snapshot.Instances[0].Vector[0] != 18*placementGiB {
		t.Fatalf("saturated resident = %+v, want measured 18 GiB", snapshot.Instances[0])
	}
	decision := (PhysicalPlanner{}).Plan(now, snapshot, Request{
		LogicalID: "new", Signature: placementSignature(), Single: 12 * placementGiB,
	})
	if decision.Action == ActionLoad {
		t.Fatalf("started an unsafe 12 GiB load beside an 18 GiB resident: %+v", decision)
	}
}

func TestPhysicalPlanner_UsesDriverFreeMemoryAndPendingReservationsOnce(t *testing.T) {
	now := placementNow
	gpu := placementFreshGPUs(now)[0]
	gpu.Capacity = 24 * placementGiB
	gpu.External = 6 * placementGiB
	snapshot := Snapshot{
		GPUs: []GPU{gpu},
		Instances: []Instance{{
			Key: "resident", LogicalID: "resident", Signature: placementSignature(),
			State: InstanceReady, Vector: []int64{12 * placementGiB}, Active: 1, Protected: true,
		}},
		Reservations: []Reservation{{Key: "pending", Vector: []int64{1 * placementGiB}}},
	}
	planner := PhysicalPlanner{}
	fitsFreeMemory := planner.Plan(now, snapshot, Request{
		LogicalID: "next", Signature: placementSignature(), Single: 4 * placementGiB,
	})
	if fitsFreeMemory.Action != ActionLoad {
		t.Fatalf("4 GiB request did not fit 6 GiB driver-free memory minus 1 GiB pending and planner headroom: %+v", fitsFreeMemory)
	}
	unsafe := planner.Plan(now, snapshot, Request{
		LogicalID: "next", Signature: placementSignature(), Single: 5 * placementGiB,
	})
	if unsafe.Action == ActionLoad {
		t.Fatalf("5 GiB request ignored real used memory, pending reservations, or planner headroom: %+v", unsafe)
	}
}

func TestFIFO_PlacementLearnsVRAMByEffectiveContext(t *testing.T) {
	now := placementNow
	gpus := placementFreshGPUs(now)
	gpus[1].Capacity = 9 * placementGiB
	f := newFakePlacementEffects(gpus)
	signature := placementSignature()
	signature.Context = 4096
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": {Request: Request{LogicalID: "m", Signature: signature, Single: 8 * placementGiB}},
	})
	cfg.InstanceMemory = func() map[string]map[string]int64 {
		return map[string]map[string]int64{"m": {"gpu-0": 20 * placementGiB}}
	}
	s := newPlacementFIFO(t, cfg, f)
	override := signature
	override.Context = 8192
	s.placement.residents["m"] = &placementResident{
		key: "m", logicalID: "m", signature: override,
		vector: []int64{8 * placementGiB, 0}, state: InstanceReady,
	}

	if _, ok := s.placementSnapshot(); !ok {
		t.Fatal("placement snapshot unavailable")
	}
	delete(s.placement.residents, "m")

	overrideDecision, ok := s.placementPlanForContext("m", 8192, now)
	if !ok || overrideDecision.Action != ActionLoad || overrideDecision.Vector[0] != 20*placementGiB {
		t.Fatalf("override context decision = %+v, ok=%t; want learned 20 GiB", overrideDecision, ok)
	}
	defaultDecision, ok := s.placementPlanForContext("m", 0, now)
	if !ok || defaultDecision.Action != ActionLoad || defaultDecision.Vector[0] != 8*placementGiB {
		t.Fatalf("default context decision = %+v, ok=%t; want configured 8 GiB", defaultDecision, ok)
	}
	if got := s.placement.cfg.Models["m"].Request.Single; got != 8*placementGiB {
		t.Fatalf("configured estimate changed to %d, want 8 GiB", got/placementGiB)
	}
}

// A split load never starts one GPU's half while the other half cannot fit: it
// waits, then commits the full vector only after both GPUs have room.
func TestFIFO_PlacementDirectSplitNoPartialStart(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	split := []int64{20 * placementGiB, 20 * placementGiB}
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"big": placementSplitModel(split)}), f)

	f.setState("busy", process.StateReady)
	s.placement.residents["busy"] = &placementResident{
		key: "busy", logicalID: "busy", signature: placementSignature(),
		vector: []int64{0, 10 * placementGiB}, state: InstanceLoading, committed: true, generation: 1,
	}
	s.placement.logicalByPhysical["busy"] = "busy"

	s.OnRequest(reqCh("big"))
	if len(f.starts) != 0 {
		t.Fatalf("started with only one GPU's half available: %+v", f.starts)
	}
	if len(s.queued) != 1 || s.reserved["big"] != 1 {
		t.Fatalf("request not kept queued with its slot: queue=%d reserved=%d", len(s.queued), s.reserved["big"])
	}

	f.setState("busy", process.StateStopped)
	delete(s.placement.residents, "busy")
	s.drainQueuePlacement()

	if len(f.starts) != 1 {
		t.Fatalf("got %d starts after both GPUs had room, want 1", len(f.starts))
	}
	if !reflect.DeepEqual(f.starts[0].plan.Vector, split) {
		t.Errorf("vector = %v, want the complete %v", f.starts[0].plan.Vector, split)
	}
}

func TestFIFO_PlacementLearnsVRAMByEffectiveSignatureAndGPU(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	signature := placementSignature()
	model := PlacementModel{Request: Request{LogicalID: "m", Signature: signature, Single: 10 * placementGiB}}
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": model})
	cfg.InstanceMemory = func() map[string]map[string]int64 {
		return map[string]map[string]int64{"m": {"gpu-0": 12 * placementGiB}}
	}
	s := newPlacementFIFO(t, cfg, f)
	s.placement.residents["m"] = &placementResident{key: "m", logicalID: "m", signature: signature, vector: []int64{10 * placementGiB, 0}, state: InstanceReady}

	if _, ok := s.placementSnapshot(); !ok {
		t.Fatal("placement snapshot unavailable")
	}
	if got := s.placement.cfg.Models["m"].Request.Single; got != 10*placementGiB {
		t.Fatalf("configured demand = %d, want 10 GiB", got/placementGiB)
	}
	if got := s.placement.cfg.Models["m"].Request.SingleByGPU; !reflect.DeepEqual(got, []int64{12 * placementGiB, 10 * placementGiB}) {
		t.Fatalf("per-GPU learned demand = %v, want [12 10] GiB", got)
	}
	if got := s.placement.residents["m"].vector[0]; got != 12*placementGiB {
		t.Fatalf("resident accounting = %d, want 12 GiB", got/placementGiB)
	}

	changed := signature
	changed.Options += ":different-kv-or-context"
	model = s.placement.cfg.Models["m"]
	model.Request = Request{LogicalID: "m", Signature: changed, Single: 8 * placementGiB}
	s.placement.cfg.Models["m"] = model
	if _, ok := s.placementSnapshot(); !ok {
		t.Fatal("placement snapshot unavailable after effective config change")
	}
	if got := s.placement.cfg.Models["m"].Request.Single; got != 8*placementGiB {
		t.Fatalf("changed effective config reused learned demand %d, want estimate 8 GiB", got/placementGiB)
	}
}

func TestFIFO_PlacementAppliesLearnedVRAMOnlyToMeasuredGPU(t *testing.T) {
	now := placementNow
	gpus := placementFreshGPUs(now)
	gpus[0].External = 12 * placementGiB
	gpus[1].Capacity = 11 * placementGiB
	f := newFakePlacementEffects(gpus)
	signature := placementSignature()
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": {Request: Request{LogicalID: "m", Signature: signature, Single: 10 * placementGiB}},
	})
	cfg.InstanceMemory = func() map[string]map[string]int64 {
		return map[string]map[string]int64{"m": {"gpu-0": 12 * placementGiB}}
	}
	s := newPlacementFIFO(t, cfg, f)
	s.placement.residents["m"] = &placementResident{
		key: "m", logicalID: "m", signature: signature,
		vector: []int64{10 * placementGiB, 0}, state: InstanceReady,
	}

	if _, ok := s.placementSnapshot(); !ok {
		t.Fatal("placement snapshot unavailable")
	}
	delete(s.placement.residents, "m")
	decision, ok := s.placementPlanForContext("m", 0, now)
	if !ok || decision.Action != ActionLoad || !reflect.DeepEqual(decision.GPUs, []string{"gpu-1"}) ||
		!reflect.DeepEqual(decision.Vector, []int64{0, 10 * placementGiB}) {
		t.Fatalf("placement with GPU-specific learned demand = %+v, ok=%t", decision, ok)
	}
}

// A distributed primary is never duplicated by the cold-burst replica fanout,
// even when the logical model also has a single-GPU demand and a spare GPU.
func TestFIFO_PlacementFanoutNeverDuplicatesSplit(t *testing.T) {
	now := placementNow
	gpus := placementFreshGPUs(now)
	gpus = append(gpus, GPU{
		UUID: "gpu-2", Rank: 2, Capacity: 24 * placementGiB, Margin: placementGiB,
		Utilization: Utilization{Percent: 0, SampledAt: now.Add(-time.Second), Valid: true},
	})
	f := newFakePlacementEffects(gpus)
	split := []int64{5 * placementGiB, 5 * placementGiB, 0}
	model := placementSplitModelWithSingle(10*placementGiB, split)
	model.MaxReplicas = 2
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": model}), f)

	f.setState("m", process.StateReady)
	s.placement.residents["m"] = &placementResident{
		key: "m", logicalID: "m", signature: placementSignature(),
		vector: append([]int64(nil), split...), state: InstanceReady,
	}
	s.placement.logicalByPhysical["m"] = "m"

	if decision, ok := s.fanoutReplicaPlan("m", "m", 2, now); ok {
		t.Fatalf("split primary was duplicated as a single-GPU replica: %+v", decision)
	}
}

// T21: a dual startup failure that is confirmed stopped clears the whole
// instance and its slot, so both GPUs are immediately usable again.
func TestFIFO_PlacementSplitStartupFailureReleasesBothGPUs_T21(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	split := []int64{12 * placementGiB, 12 * placementGiB}
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"dual": placementSplitModel(split),
		"next": placementSplitModel(split),
	})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("dual"))
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}
	start := f.starts[0]
	f.setState("dual", process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: "dual", Generation: start.generation, Err: fmt.Errorf("dual startup failed")})

	if f.errored("dual") != 1 || f.served("dual") != 0 {
		t.Errorf("want one controlled error and no serve: %+v", f.grants)
	}
	if len(s.reserved) != 0 {
		t.Errorf("slot not released: %v", s.reserved)
	}
	if len(s.placement.residents) != 0 {
		t.Errorf("confirmed-stopped dual instance still accounted: %+v", s.placement.residents)
	}

	s.OnRequest(reqCh("next"))
	if len(f.starts) != 2 {
		t.Fatalf("both GPUs were not released together: %+v", f.starts)
	}
	if !reflect.DeepEqual(f.starts[1].plan.Vector, split) {
		t.Errorf("retry vector = %v, want %v", f.starts[1].plan.Vector, split)
	}
}

// T21: when a failed dual startup cannot be confirmed stopped, the complete
// vector stays conservatively charged on both GPUs and blocks the next dual
// load instead of assuming either half exited.
func TestFIFO_PlacementSplitStartupUnconfirmedRemainsCharged_T21(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	split := []int64{12 * placementGiB, 12 * placementGiB}
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"dual": placementSplitModel(split),
		"next": placementSplitModel(split),
	})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("dual"))
	start := f.starts[0]
	f.setState("dual", process.StateStopping)
	s.OnSwapDone(SwapDone{ModelID: "dual", Generation: start.generation, Err: fmt.Errorf("dual startup failed")})

	if f.errored("dual") != 1 || f.served("dual") != 0 {
		t.Errorf("want one controlled error and no serve: %+v", f.grants)
	}
	resident := s.placement.residents["dual"]
	if resident == nil || !reflect.DeepEqual(resident.vector, split) {
		t.Fatalf("unconfirmed dual exit must keep the full vector charged: %+v", resident)
	}

	s.OnRequest(reqCh("next"))
	if len(f.starts) != 1 {
		t.Errorf("started another dual load while the failed one was still charged: %+v", f.starts)
	}
	if len(s.queued) != 1 {
		t.Errorf("request not blocked by the charged instance: %v", s.queued)
	}
}

// A split load requested through an alias keeps the canonical physical key and
// returns the original alias request to the caller when it is served.
func TestFIFO_PlacementSplitAliasUsesCanonical(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	split := []int64{10 * placementGiB, 10 * placementGiB}
	cfg := placementConfig(f, &now, map[string]PlacementModel{"dual": placementSplitModel(split)})
	cfg.Aliases = map[string]string{"dual-alias": "dual"}
	s := newPlacementFIFO(t, cfg, f)

	aliasReq := reqCh("dual-alias")
	s.OnRequest(aliasReq)

	if len(f.starts) != 1 || f.starts[0].model != "dual" {
		t.Fatalf("starts = %+v, want one canonical dual load", f.starts)
	}
	if s.reserved["dual"] != 1 {
		t.Errorf("reserved[dual] = %d, want 1", s.reserved["dual"])
	}

	f.setState("dual", process.StateReady)
	s.OnSwapDone(f.done("dual", nil))

	grants := f.servedGrants("dual")
	if len(grants) != 1 || grants[0].req.Respond != aliasReq.Respond {
		t.Fatalf("grants = %+v, want the original alias request", grants)
	}
}

// T19: a 40 GiB split at the head of the queue cannot start while two busy
// small residents hold the GPUs. It becomes the single claim owner: younger
// loads that would consume either GPU wait, reuse of a ready resident still
// serves, and when the victims go idle the owner stops both whole processes and
// starts one complete 20+20 vector, never a partial one.
func TestFIFO_PlacementClaimHeadReservesForBigSplit_T19(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	split := []int64{20 * placementGiB, 20 * placementGiB}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"big":    placementSplitModel(split),
		"busy-a": placementModel(10 * placementGiB),
		"busy-b": placementModel(10 * placementGiB),
		"small":  placementModel(12 * placementGiB),
	}, &now, 0)

	seedEvictionResident(s, f, "busy-a", "busy-a", 10*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "busy-b", "busy-b", 10*placementGiB, 1, placementAgo(30))
	s.inFlight["busy-a"] = 1
	s.inFlight["busy-b"] = 1
	s.reserved["busy-a"] = 1
	s.reserved["busy-b"] = 1

	big := reqCh("big")
	s.OnRequest(big)
	if len(f.starts) != 0 {
		t.Fatalf("big started without its complete plan: %+v", f.starts)
	}
	claim := s.placement.claim
	if claim == nil || claim.respond != big.Respond {
		t.Fatalf("head request is not the claim owner: %+v", claim)
	}
	wantNeed := map[string]int64{"gpu-0": 20 * placementGiB, "gpu-1": 20 * placementGiB}
	if !reflect.DeepEqual(claim.need, wantNeed) {
		t.Errorf("claim need = %v, want the full split vector %v", claim.need, wantNeed)
	}

	// The claim is not VRAM: only residents are accounted and both GPUs keep
	// their real 13 GiB available.
	snapshot, ok := s.placementSnapshot()
	if !ok {
		t.Fatal("snapshot failed on a valid inventory")
	}
	if len(snapshot.Reservations) != 0 {
		t.Errorf("claim leaked into the snapshot as a reservation: %+v", snapshot.Reservations)
	}
	used, avail := placementResources(snapshot)
	if !reflect.DeepEqual(used, []int64{10 * placementGiB, 10 * placementGiB}) {
		t.Errorf("used = %v, want only the residents", used)
	}
	if !reflect.DeepEqual(avail, []int64{13 * placementGiB, 13 * placementGiB}) {
		t.Errorf("available = %v, want the real 13 GiB per GPU", avail)
	}
	decision := s.placementPlanForTest(t, "big")
	if decision.Action != ActionWait || len(decision.Deficit) != 2 {
		t.Fatalf("owner plan = %s/%s deficit %+v, want a two-GPU wait", decision.Action, decision.Reason, decision.Deficit)
	}

	// A younger load that would fit on gpu-0 must not consume it.
	small := reqCh("small")
	s.OnRequest(small)
	if len(f.starts) != 0 {
		t.Fatalf("younger load started on a claimed GPU: %+v", f.starts)
	}
	if len(s.queued) != 2 || s.queued[0].Respond != big.Respond || s.queued[1].Respond != small.Respond {
		t.Fatalf("queue = %v, want the owner followed by the younger request", s.queued)
	}
	if s.reserved["small"] != 1 {
		t.Errorf("reserved[small] = %d, want its admitted slot kept", s.reserved["small"])
	}

	// Reuse of an existing ready resident is still compatible.
	s.OnRequest(reqCh("busy-a"))
	if f.served("busy-a") != 1 {
		t.Fatalf("reuse was blocked by the claim: %+v", f.grants)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "busy-a"})
	if len(f.stops) != 0 {
		t.Fatalf("stopped a victim while the other one was still busy: %+v", f.stops)
	}

	// Idling busy-a alone cannot satisfy the split, so nothing is stopped.
	s.OnServeDone(ServeDoneEvent{ModelID: "busy-a"})
	if len(f.stops) != 0 {
		t.Fatalf("stopped a partial victim set: %+v", f.stops)
	}

	// Idling busy-b completes the plan: both whole victims stop and one full
	// vector starts.
	s.OnServeDone(ServeDoneEvent{ModelID: "busy-b"})
	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"busy-a", "busy-b"}) {
		t.Fatalf("stops = %+v, want both whole victims exactly once", f.stops)
	}
	bigStarts := 0
	for _, start := range f.starts {
		if start.model != "big" {
			continue
		}
		bigStarts++
		if !reflect.DeepEqual(start.plan.Vector, split) {
			t.Errorf("big started with vector %v, want the complete %v", start.plan.Vector, split)
		}
	}
	if bigStarts != 1 {
		t.Errorf("big started %d times, want exactly one complete load", bigStarts)
	}
	if s.placement.claim != nil && s.placement.claim.respond == big.Respond {
		t.Errorf("claim not released after the full vector committed")
	}
	if resident := s.placement.residents["big"]; resident == nil || !resident.committed || !reflect.DeepEqual(resident.vector, split) {
		t.Errorf("resident = %+v, want one committed full vector", resident)
	}
}

// T20: two concurrent dual requests produce exactly one claim owner. Cancelling
// the owner releases the claim to the next head instead of forming a cycle,
// and the second request starts one complete vector once the blocker leaves.
func TestFIFO_PlacementSingleClaimOwner_T20(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	split := []int64{20 * placementGiB, 20 * placementGiB}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"dual-a": placementSplitModel(split),
		"dual-b": placementSplitModel(split),
	}, &now, 0)
	seedEvictionResident(s, f, "hold", "hold", 10*placementGiB, 0, placementAgo(30))
	s.inFlight["hold"] = 1
	s.reserved["hold"] = 1

	first := reqCh("dual-a")
	s.OnRequest(first)
	if claim := s.placement.claim; claim == nil || claim.respond != first.Respond {
		t.Fatalf("first request did not become the owner: %+v", claim)
	}

	second := reqCh("dual-b")
	s.OnRequest(second)
	if claim := s.placement.claim; claim == nil || claim.respond != first.Respond {
		t.Fatalf("a second request replaced the owner (circular claim risk): %+v", claim)
	}
	if len(s.queued) != 2 {
		t.Fatalf("queue = %v, want both requests", s.queued)
	}
	if len(f.starts) != 0 || len(f.stops) != 0 {
		t.Fatalf("acted without a complete plan: starts=%+v stops=%+v", f.starts, f.stops)
	}

	// Cancelling the owner releases the claim; the next head may own it.
	s.OnCancel(first)
	if claim := s.placement.claim; claim == nil || claim.respond != second.Respond {
		t.Fatalf("claim was not transferred after owner cancel: %+v", claim)
	}
	if len(f.starts) != 0 {
		t.Fatalf("second started while hold was still busy: %+v", f.starts)
	}

	// The blocking resident finishes: the second request evicts it and starts
	// one complete vector.
	s.OnServeDone(ServeDoneEvent{ModelID: "hold"})
	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"hold"}) {
		t.Fatalf("stops = %+v, want the whole hold process", f.stops)
	}
	if len(f.starts) != 1 || f.starts[0].model != "dual-b" || !reflect.DeepEqual(f.starts[0].plan.Vector, split) {
		t.Fatalf("starts = %+v, want one complete dual-b vector", f.starts)
	}
	if s.placement.claim != nil && s.placement.claim.respond == second.Respond {
		t.Errorf("claim not released when the load committed")
	}
	if s.reserved["dual-b"] != 1 {
		t.Errorf("reserved[dual-b] = %d, want the preserved slot", s.reserved["dual-b"])
	}
}

// T20 expiry variant: the owner's deadline releases its claim so the younger
// request becomes the owner, and the younger deadline then clears it entirely.
func TestFIFO_PlacementClaimExpiryReleases_T20(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	split := []int64{20 * placementGiB, 20 * placementGiB}
	cfg := placementConfig(f.fakePlacementEffects, &now, map[string]PlacementModel{
		"dual-a": placementSplitModel(split),
		"dual-b": placementSplitModel(split),
	})
	cfg.QueueTimeout = 30 * time.Second
	s := NewFIFO("claim-expiry", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, f)
	if err := s.EnablePlacement(cfg); err != nil {
		t.Fatalf("EnablePlacement: %v", err)
	}
	seedEvictionResident(s, f, "hold", "hold", 10*placementGiB, 0, placementAgo(30))
	s.inFlight["hold"] = 1
	s.reserved["hold"] = 1

	first := reqCh("dual-a")
	s.OnRequest(first)
	now = now.Add(10 * time.Second)
	second := reqCh("dual-b")
	s.OnRequest(second)
	if claim := s.placement.claim; claim == nil || claim.respond != first.Respond {
		t.Fatalf("owner = %+v, want the first request", claim)
	}

	now = now.Add(20 * time.Second) // first deadline; second still has 10s
	s.OnPlacementTimer()
	if len(timeoutGrants(f.fakePlacementEffects)) != 1 {
		t.Fatalf("timeouts = %+v, want exactly the first request", f.grants)
	}
	if claim := s.placement.claim; claim == nil || claim.respond != second.Respond {
		t.Fatalf("expired owner's claim was not released/transferred: %+v", claim)
	}

	now = now.Add(10 * time.Second)
	s.OnPlacementTimer()
	if s.placement.claim != nil {
		t.Errorf("claim survived its owner's deadline: %+v", s.placement.claim)
	}
	if len(timeoutGrants(f.fakePlacementEffects)) != 2 {
		t.Errorf("timeouts = %+v, want both requests", f.grants)
	}
	if s.reserved["dual-a"] != 0 || s.reserved["dual-b"] != 0 {
		t.Errorf("request slots leaked after expiry: %v", s.reserved)
	}
}

// A claim is logical future capacity: it adds no reservation, changes no
// available bytes, blocks only loads on its GPUs, and leaves a disjoint load
// admissible.
func TestFIFO_PlacementClaimIsLogicalCapacity(t *testing.T) {
	now := placementNow
	gpus := placementFreshGPUs(now)
	gpus = append(gpus, GPU{
		UUID: "gpu-2", Rank: 2, Capacity: 24 * placementGiB, Margin: placementGiB,
		Utilization: Utilization{Percent: 0, SampledAt: now.Add(-time.Second), Valid: true},
	})
	f := newEvictionEffects(gpus)
	split := []int64{20 * placementGiB, 20 * placementGiB, 0}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"big":    placementSplitModel(split),
		"busy-a": placementModel(10 * placementGiB),
		"busy-b": placementModel(10 * placementGiB),
		"small":  placementModel(12 * placementGiB),
		"wide":   placementModel(18 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "busy-a", "busy-a", 10*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "busy-b", "busy-b", 10*placementGiB, 1, placementAgo(30))
	s.inFlight["busy-a"] = 1
	s.inFlight["busy-b"] = 1
	s.reserved["busy-a"] = 1
	s.reserved["busy-b"] = 1

	big := reqCh("big")
	s.OnRequest(big)
	claim := s.placement.claim
	if claim == nil || claim.respond != big.Respond {
		t.Fatalf("owner = %+v, want big", claim)
	}
	if len(claim.need) != 2 || claim.need["gpu-0"] != 20*placementGiB || claim.need["gpu-1"] != 20*placementGiB {
		t.Errorf("claim need = %v, want only the two positive split GPUs", claim.need)
	}

	snapshot, ok := s.placementSnapshot()
	if !ok {
		t.Fatal("snapshot failed on a valid inventory")
	}
	if len(snapshot.Reservations) != 0 {
		t.Errorf("claim leaked into the snapshot as a reservation: %+v", snapshot.Reservations)
	}
	used, avail := placementResources(snapshot)
	if !reflect.DeepEqual(used, []int64{10 * placementGiB, 10 * placementGiB, 0}) {
		t.Errorf("used = %v, want only the residents", used)
	}
	if !reflect.DeepEqual(avail, []int64{13 * placementGiB, 13 * placementGiB, 23 * placementGiB}) {
		t.Errorf("available = %v, want the real capacity", avail)
	}
	for i, gpu := range snapshot.GPUs {
		if avail[i] < 0 {
			t.Errorf("gpu %s available = %d, want no negative overcommit", gpu.UUID, avail[i])
		}
		if used[i] > gpu.Capacity-gpu.Margin {
			t.Errorf("gpu %s used = %d over effective capacity %d", gpu.UUID, used[i], gpu.Capacity-gpu.Margin)
		}
	}
	if decision := s.placementPlanForTest(t, "big"); decision.Action != ActionWait {
		t.Fatalf("claim made the owner's plan look startable: %+v", decision)
	}

	// A load that only needs the unclaimed GPU proceeds.
	s.OnRequest(reqCh("wide"))
	if len(f.starts) != 1 || f.starts[0].model != "wide" {
		t.Fatalf("disjoint load did not start: %+v", f.starts)
	}
	assertGPU(t, f.starts[0], "gpu-2")
	if s.placement.claim == nil || s.placement.claim.respond != big.Respond {
		t.Errorf("disjoint load disturbed the owner: %+v", s.placement.claim)
	}

	// A load that would consume a claimed GPU waits.
	s.OnRequest(reqCh("small"))
	if len(f.starts) != 1 {
		t.Fatalf("younger load consumed a claimed GPU: %+v", f.starts)
	}
	if len(s.queued) != 2 || s.queued[1].Model != "small" {
		t.Errorf("queue = %v, want the owner followed by small waiting", s.queued)
	}
}

// A single-GPU request at the head claims every viable alternative, and drops
// an alternative that external pressure makes unusable instead of holding it.
func TestFIFO_PlacementSingleClaimAlternatives(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"m": placementModel(20 * placementGiB),
		"a": placementModel(10 * placementGiB),
		"b": placementModel(10 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "a", "a", 10*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "b", "b", 10*placementGiB, 1, placementAgo(30))
	s.inFlight["a"] = 1
	s.inFlight["b"] = 1

	s.OnRequest(reqCh("m"))
	claim := s.placement.claim
	if claim == nil {
		t.Fatal("single request at the head did not become the owner")
	}
	want := map[string]int64{"gpu-0": 20 * placementGiB, "gpu-1": 20 * placementGiB}
	if !reflect.DeepEqual(claim.need, want) {
		t.Fatalf("claim need = %v, want both alternatives %v", claim.need, want)
	}

	f.gpus[0].External = 15 * placementGiB
	s.drainQueuePlacement()
	claim = s.placement.claim
	if claim == nil || claim.need["gpu-0"] != 0 || claim.need["gpu-1"] != 20*placementGiB {
		t.Fatalf("claim did not drop the externally unusable GPU: %+v", claim)
	}
}

// TestFIFO_PlacementQueuedRequestsWithMaxQueued verifies that the per-model
// total admission limit respects concurrencyLimit * maxReplicas + maxQueuedRequestsPerModel.
// With concurrencyLimit=1, maxReplicas=1, maxQueuedRequestsPerModel=2, the total
// limit is 3, so up to 3 requests may be admitted; a 4th request is rejected.
func TestFIFO_PlacementQueuedRequestsWithMaxQueued(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": placementModel(10 * placementGiB),
	})
	cfg.MaxQueuedRequestsPerModel = 2
	s := newPlacementFIFO(t, cfg, f)
	s.limits["m"] = 1

	// Verify the logical limit computes correctly.
	if got := s.logicalLimit("m"); got != 3 {
		t.Errorf("logicalLimit(m) = %d, want 3", got)
	}

	// Admit three requests; all should be accepted since the total limit is 3.
	a1 := reqCh("m")
	s.OnRequest(a1)
	// Wait for reservation to be set (admission is synchronous in the test).
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after first, want 1", s.reserved["m"])
	}

	a2 := reqCh("m")
	s.OnRequest(a2)
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after second, want 2", s.reserved["m"])
	}

	a3 := reqCh("m")
	s.OnRequest(a3)
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after third, want 3", s.reserved["m"])
	}

	// A 4th request should be rejected because the total limit (3) is exhausted.
	a4 := reqCh("m")
	a4.Admit = make(chan error, 1)
	s.OnRequest(a4)
	// The 4th request should receive an explicit concurrency error.
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after 4th rejected, want 3", s.reserved["m"])
	}
	select {
	case err := <-a4.Admit:
		if _, ok := err.(swaputil.ConcurrencyLimitError); !ok {
			t.Errorf("overflow admission error = %T (%v), want ConcurrencyLimitError", err, err)
		}
	default:
		t.Error("overflow admission did not return a concurrency error")
	}
	s.limits["m"] = int(^uint(0) >> 1)
	if got := s.logicalLimit("m"); got != int(^uint(0)>>1) {
		t.Errorf("logicalLimit addition overflowed: got %d, want MaxInt", got)
	}
}

func TestFIFO_PlacementOpenClawBurstUsesConfiguredConcurrencyLimit(t *testing.T) {
	loaded, err := config.LoadConfigFromReader(strings.NewReader(`models:
  m:
    cmd: echo model
    proxy: http://localhost:8080
    concurrencyLimit: 1
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	if got := loaded.Models["m"].ConcurrencyLimit; got != 1 {
		t.Fatalf("loaded concurrencyLimit = %d, want 1", got)
	}

	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	placement := placementConfig(f, &now, map[string]PlacementModel{
		"m": placementModel(10 * placementGiB), // maxReplicas unset: one physical copy
	})
	placement.MaxQueuedRequestsPerModel = 3
	s := NewFIFO("placement-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, loaded.Models, f)
	if err := s.EnablePlacement(placement); err != nil {
		t.Fatalf("EnablePlacement: %v", err)
	}
	if got := s.limit("m"); got != 1 {
		t.Fatalf("scheduler limit = %d, want config concurrencyLimit 1", got)
	}

	requests := []HandlerReq{reqCh("m"), reqCh("m"), reqCh("m"), reqCh("m")}
	for _, request := range requests {
		s.OnRequest(request)
	}
	if got := len(f.starts); got != 1 {
		t.Fatalf("four-request burst started %d processes, want one", got)
	}
	if got := f.served("m"); got != 0 {
		t.Fatalf("requests served before process readiness = %d, want 0", got)
	}
	if got := len(s.queued); got != 3 {
		t.Fatalf("queued burst requests = %d, want 3", got)
	}
	if got := s.reserved["m"]; got != 4 {
		t.Fatalf("admitted reservations = %d, want active plus three bounded waiters", got)
	}
	fifth := reqCh("m")
	s.OnRequest(fifth)
	select {
	case admitErr := <-fifth.Admit:
		if _, ok := admitErr.(swaputil.ConcurrencyLimitError); !ok {
			t.Fatalf("fifth request error = %T (%v), want bounded admission error", admitErr, admitErr)
		}
	default:
		t.Fatal("request beyond active plus three queue slots was not rejected")
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation})
	if got := f.served("m"); got != 1 {
		t.Fatalf("ready process served %d requests, want one at concurrencyLimit 1", got)
	}
	if got := len(f.starts); got != 1 || len(s.queued) != 3 {
		t.Fatalf("burst duplicated process or lost waiters: starts=%d queued=%d", got, len(s.queued))
	}

	for wantServed := 2; wantServed <= 4; wantServed++ {
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})
		if got := f.served("m"); got != wantServed {
			t.Fatalf("served after sequential completion = %d, want %d", got, wantServed)
		}
		if got := len(f.starts); got != 1 {
			t.Fatalf("sequential waiter started another process: %d starts", got)
		}
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(s.reserved) != 0 || len(s.inFlight) != 0 || len(s.queued) != 0 {
		t.Fatalf("burst left scheduler state: reserved=%v inFlight=%v queued=%d", s.reserved, s.inFlight, len(s.queued))
	}
}

// TestFIFO_PlacementCancellationReleasesQueueSlot verifies that cancelling a
// request releases its slot, allowing subsequent requests to proceed. With
// concurrencyLimit=1, maxReplicas=1, maxQueuedRequestsPerModel=2, the total
// logical limit is 3, so up to 3 requests may be admitted.
func TestFIFO_PlacementCancellationReleasesQueueSlot(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": placementModel(10 * placementGiB),
	})
	cfg.MaxQueuedRequestsPerModel = 2
	s := newPlacementFIFO(t, cfg, f)
	s.limits["m"] = 1

	// Admit three requests; all are accepted since the total logical limit is 3.
	first := reqCh("m")
	s.OnRequest(first)
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after first, want 1", s.reserved["m"])
	}

	second := reqCh("m")
	s.OnRequest(second)
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after second, want 2", s.reserved["m"])
	}

	third := reqCh("m")
	s.OnRequest(third)
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after third, want 3", s.reserved["m"])
	}
	if len(s.queued) != 2 {
		t.Fatalf("queued = %d before cancellation, want two genuine waiters", len(s.queued))
	}

	// Cancel the second request.
	s.OnCancel(second)
	// reserved should decrease by 1.
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after cancelling second, want 2", s.reserved["m"])
	}

	// Complete the active load.
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	// The third request was a waiter in the active swap and should now be granted.
	// After OnSwapDone completes the active swap and grants the waiter, reserved
	// is 2 (one active slot remains from the original three, since the third
	// request now occupies it).
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after third served, want 2", s.reserved["m"])
	}
}

// TestFIFO_PlacementQueueAdvancesOneAtCompletion verifies that when requests
// are queued beyond the active+replica slots, each completion grants exactly one
// new queued request until the queue is drained, respecting the per-process
// concurrency limit and maxQueuedRequestsPerModel.
func TestFIFO_PlacementQueueAdvancesOneAtCompletion(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": placementModel(10 * placementGiB),
	})
	cfg.MaxQueuedRequestsPerModel = 2
	s := newPlacementFIFO(t, cfg, f)
	s.limits["m"] = 1

	// Admit three requests; all should be accepted since the total limit is 3.
	a1 := reqCh("m")
	s.OnRequest(a1)
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after first, want 1", s.reserved["m"])
	}

	a2 := reqCh("m")
	s.OnRequest(a2)
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after second, want 2", s.reserved["m"])
	}

	a3 := reqCh("m")
	s.OnRequest(a3)
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after third, want 3", s.reserved["m"])
	}

	// Complete the first active load; the next queued request should be granted.
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if s.reserved["m"] != 3 {
		t.Errorf("reserved[m] = %d after first completion, want 3", s.reserved["m"])
	}
	if s.inFlight["m"] != 1 {
		t.Errorf("inFlight[m] = %d after first completion, want 1", s.inFlight["m"])
	}

	// Serve the first request.
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 2 {
		t.Errorf("reserved[m] = %d after first served, want 2", s.reserved["m"])
	}
	if s.inFlight["m"] != 1 {
		t.Errorf("inFlight[m] = %d after first served, want 1", s.inFlight["m"])
	}

	// Serve the second request (was next in queue).
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after second served, want 1", s.reserved["m"])
	}
	if s.inFlight["m"] != 1 {
		t.Errorf("inFlight[m] = %d after second served, want 1", s.inFlight["m"])
	}

	// Serve the third and final request.
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after third served, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after third served, want 0", s.inFlight["m"])
	}
}

// TestFIFO_PlacementTimeoutReleasesQueueSlot verifies that a fake-clock timeout
// releases queued request slots. With QueueTimeout set, an admitted request that
// exceeds the deadline is resolved with a placement timeout error, releasing its
// reservation and allowing the next queued request to proceed.
func TestFIFO_PlacementTimeoutReleasesQueueSlot(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	cfg := placementConfig(f, &now, map[string]PlacementModel{
		"m": placementModel(10 * placementGiB),
	})
	cfg.QueueTimeout = 1 * time.Minute
	cfg.MaxQueuedRequestsPerModel = 1
	s := newPlacementFIFO(t, cfg, f)
	s.limits["m"] = 1

	// Keep the first request loading, then admit a second request into the real
	// waiter queue. QueueTimeout also covers the load at the head.
	a1 := reqCh("m")
	s.OnRequest(a1)
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d after first admission, want 1", s.reserved["m"])
	}

	a2 := reqCh("m")
	s.OnRequest(a2)
	if len(s.queued) != 1 {
		t.Fatalf("queued = %d before timeout, want one waiting request", len(s.queued))
	}
	// Advance the clock past the queue timeout so both requests expire.
	now = now.Add(2 * time.Minute)
	s.OnPlacementTimer()

	// The timed-out request should have been errored and its slot released.
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after timeout, want 0", s.reserved["m"])
	}
	if s.inFlight["m"] != 0 {
		t.Errorf("inFlight[m] = %d after timeout, want 0", s.inFlight["m"])
	}
	// No grants should have been served (the timed-out request gets an error).
	if f.served("m") != 0 {
		t.Errorf("served[m] = %d after timeout, want 0", f.served("m"))
	}
	if f.errored("m") != 2 {
		t.Errorf("errored[m] = %d after timeout, want 2", f.errored("m"))
	}
	// After the timeout, the queue should be empty and no in-flight request remains.
	if len(s.queued) != 0 {
		t.Errorf("queued should be empty after timeout, got %v", s.queued)
	}
}

// A context override rides through planning into the load decision and the
// resident signature, so the process is started for exactly that context.
func TestFIFO_PlacementContextOverrideColdLoad(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": model}), f)

	overridden := reqCh("m")
	overridden.ContextTokens = 65536
	s.OnRequest(overridden)

	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}
	if got := f.starts[0].plan.Context; got != 65536 {
		t.Errorf("load decision context = %d, want 65536", got)
	}
	resident := s.placement.residents["m"]
	if resident == nil || resident.signature.Context != 65536 {
		t.Fatalf("resident = %+v, want signature context 65536", resident)
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 1 {
		t.Errorf("served = %d, want 1", f.served("m"))
	}
}

// Without an override the existing zero-context signature is unchanged.
func TestFIFO_PlacementNoContextOverrideKeepsZero(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": model}), f)

	s.OnRequest(reqCh("m"))

	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}
	if got := f.starts[0].plan.Context; got != 0 {
		t.Errorf("load decision context = %d, want 0", got)
	}
	if resident := s.placement.residents["m"]; resident == nil || resident.signature.Context != 0 {
		t.Fatalf("resident = %+v, want signature context 0", resident)
	}
}

// A request without an override returns the resident to the model's configured
// context, then later overrides can transition it back again.
func TestFIFO_PlacementContextMismatchKeepsReadyResident(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	f.stopConfirms = true
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": model}), f)

	first := reqCh("m")
	first.ContextTokens = 65536
	s.OnRequest(first)
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})

	second := reqCh("m")
	second.ContextTokens = 0
	s.OnRequest(second)

	if len(f.stops) != 1 || len(f.starts) != 2 || f.starts[1].plan.Context != 0 {
		t.Fatalf("default request did not transition to configured context: stops=%+v starts=%+v", f.stops, f.starts)
	}
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if resident := s.placement.residents["m"]; resident == nil || resident.signature.Context != 0 {
		t.Fatalf("resident = %+v, want the configured context 0", resident)
	}

	third := reqCh("m")
	third.ContextTokens = 65536
	s.OnRequest(third)
	if len(f.stops) != 2 || len(f.starts) != 3 || f.starts[2].plan.Context != 65536 {
		t.Errorf("context override did not transition back to 65536: stops=%+v starts=%+v", f.stops, f.starts)
	}
}

// An incompatible request while the context is loading neither starts a
// process nor joins the load's waiters.
func TestFIFO_PlacementContextMismatchDoesNotJoinLoad(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(placementFreshGPUs(now))
	f.stopConfirms = true
	model := placementModel(10 * placementGiB)
	model.Request.Signature.Context = 0
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": model}), f)

	first := reqCh("m")
	first.ContextTokens = 65536
	s.OnRequest(first)
	if sw := s.active["m"]; sw == nil || len(sw.waiters) != 1 {
		t.Fatalf("first load not active with one waiter: %+v", sw)
	}

	second := reqCh("m")
	second.ContextTokens = 0
	s.OnRequest(second)

	if len(f.starts) != 1 {
		t.Fatalf("incompatible context started another process: %+v", f.starts)
	}
	if got := len(s.active["m"].waiters); got != 1 {
		t.Errorf("incompatible request joined the load: %d waiters, want 1", got)
	}
	if f.errored("m") != 0 || len(s.queued) != 1 {
		t.Fatalf("incompatible context should wait for the original load: errors=%d queued=%d", f.errored("m"), len(s.queued))
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 1 {
		t.Errorf("served = %d, want original request served before transition", f.served("m"))
	}
	if len(f.starts) != 1 || f.errored("m") != 0 {
		t.Fatalf("transition interrupted or rejected the original load: starts=%+v grants=%+v", f.starts, f.grants)
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if len(f.stops) != 1 || len(f.starts) != 2 || f.starts[1].plan.Context != 0 {
		t.Fatalf("configured-context reload after original request: stops=%+v starts=%+v", f.stops, f.starts)
	}
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 2 {
		t.Fatalf("served = %d after transition, want both requests", f.served("m"))
	}
}

// The cold-burst fanout is suppressed for an overridden context: the second
// copy would have to match an override whose real memory is not planned.
func TestFIFO_PlacementContextOverrideSuppressesFanout(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 3))
	s, _ := newReplicaFIFO(t, f, map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 10)

	burst := []HandlerReq{reqCh("m"), reqCh("m"), reqCh("m"), reqCh("m")}
	for i := range burst {
		burst[i].ContextTokens = 65536
	}
	for _, r := range burst {
		s.OnRequest(r)
	}
	if len(f.starts) != 1 {
		t.Fatalf("burst did not coalesce into one primary load: %+v", f.starts)
	}
	if got := f.starts[0].plan.Context; got != 65536 {
		t.Errorf("primary load context = %d, want 65536", got)
	}

	completeReplicaLoad(t, s, f, "m")
	if len(f.starts) != 1 {
		t.Fatalf("an overridden context was fanned out: %+v", f.starts)
	}
	if f.served("m") != 4 {
		t.Errorf("primary served %d callers, want all 4", f.served("m"))
	}
}

func TestExponentialMovingAverageAdaptsToRecentSamples(t *testing.T) {
	mean, count := exponentialMovingAverage(0, 0, 4*time.Second)
	if mean != 4*time.Second || count != 1 {
		t.Fatalf("first sample = %v/%d, want 4s/1", mean, count)
	}
	mean, count = exponentialMovingAverage(mean, count, 8*time.Second)
	if mean != 5*time.Second || count != 2 {
		t.Fatalf("second sample = %v/%d, want 5s/2", mean, count)
	}
	mean, count = exponentialMovingAverage(mean, count, time.Second)
	if mean != 4*time.Second || count != 3 {
		t.Fatalf("recent faster sample = %v/%d, want 4s/3", mean, count)
	}
}

func TestRestrictSnapshotForRequest_ForceEvictsOnlyTargetGPU(t *testing.T) {
	const mib = int64(1 << 20)
	now := placementNow
	snapshot := Snapshot{
		GPUs: []GPU{
			{UUID: "gpu-target", Rank: 0, Capacity: 24576 * mib, Margin: 600 * mib},
			{UUID: "gpu-other", Rank: 1, Capacity: 24576 * mib, Margin: 600 * mib},
		},
		Instances: []Instance{
			{Key: "gemma", LogicalID: "gemma", State: InstanceReady, Vector: []int64{19500 * mib, 0}, LastActive: now.Add(time.Second)},
			{Key: "coder", LogicalID: "coder", State: InstanceReady, Vector: []int64{0, 20000 * mib}, LastActive: now},
		},
	}
	restrictSnapshotForRequest(snapshot, []string{"gpu-target"}, "q35")
	decision := (PhysicalPlanner{}).Plan(now, snapshot, Request{
		LogicalID: "q35",
		Single:    20000 * mib,
		Split:     []int64{11500 * mib, 11500 * mib},
	})
	if decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle || len(decision.Victims) != 1 || decision.Victims[0].Instance != "gemma" {
		t.Fatalf("forced target decision = %+v, want eviction of gemma on gpu-target only", decision)
	}
}

func TestFIFO_PlacementPreferEvictsOnPreferredGPU(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	q35 := placementModel(20 * placementGiB)
	q35.Request.Split = []int64{11500 * int64(1<<20), 11500 * int64(1<<20)}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"q35":   q35,
		"gemma": placementModel(19 * placementGiB),
		"coder": placementModel(20 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "gemma", "gemma", 19*placementGiB, 0, now.Add(time.Second))
	seedEvictionResident(s, f, "coder", "coder", 20*placementGiB, 1, now)

	req := reqChWithPlacement("q35", "prefer", "gpu-0")
	decision, ok := s.placementPlanForRequest(req, "q35", now)
	if !ok || decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle || len(decision.GPUs) != 1 || decision.GPUs[0] != "gpu-0" || len(decision.Victims) != 1 || decision.Victims[0].Instance != "gemma" {
		t.Fatalf("preferred plan = %+v (valid=%t), want gpu-0 with gemma victim", decision, ok)
	}
}

func TestFIFO_PlacementPersistentForceEvictsOnlyTargetGPU(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	q35 := placementModel(20 * placementGiB)
	q35.Request.Split = []int64{11500 * int64(1<<20), 11500 * int64(1<<20)}
	q35.Policy = PlacementPolicy{Mode: "force", GPUs: []string{"gpu-0"}}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"q35":   q35,
		"gemma": placementModel(19 * placementGiB),
		"coder": placementModel(20 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "gemma", "gemma", 19*placementGiB, 0, now.Add(time.Second))
	seedEvictionResident(s, f, "coder", "coder", 20*placementGiB, 1, now)

	decision, ok := s.placementPlanForRequest(reqCh("q35"), "q35", now)
	if !ok || decision.Action != ActionLoad || decision.Reason != ReasonEvictSingle || len(decision.GPUs) != 1 || decision.GPUs[0] != "gpu-0" || len(decision.Victims) != 1 || decision.Victims[0].Instance != "gemma" {
		t.Fatalf("persistent force plan = %+v (valid=%t), want gpu-0 with gemma victim", decision, ok)
	}
}

func TestFIFO_PlacementPreferUsesEmptyFallbackBeforeEvictingPreferredGPU(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	q35 := placementModel(20 * placementGiB)
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"q35":   q35,
		"gemma": placementModel(19 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "gemma", "gemma", 19*placementGiB, 0, now)

	req := reqChWithPlacement("q35", "prefer", "gpu-0")
	decision, ok := s.placementPlanForRequest(req, "q35", now)
	if !ok || decision.Action != ActionLoad || decision.Reason != ReasonDirectSingle || len(decision.GPUs) != 1 || decision.GPUs[0] != "gpu-1" || len(decision.Victims) != 0 {
		t.Fatalf("soft preference plan = %+v (valid=%t), want direct load on empty gpu-1", decision, ok)
	}
}

func TestFIFO_PlacementClaimTransfersBeforePlanningYoungerRequest(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"big":    placementSplitModel([]int64{20 * placementGiB, 20 * placementGiB}),
		"busy-a": placementModel(10 * placementGiB), "busy-b": placementModel(10 * placementGiB),
		"small": placementModel(12 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "busy-a", "busy-a", 10*placementGiB, 0, now)
	seedEvictionResident(s, f, "busy-b", "busy-b", 10*placementGiB, 1, now)
	s.inFlight["busy-a"], s.inFlight["busy-b"] = 1, 1
	s.reserved["busy-a"], s.reserved["busy-b"] = 1, 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := reqChWithCtx("big", ctx)
	s.OnRequest(first)
	head := reqCh("big")
	s.OnRequest(head)
	young := reqChWithPlacement("small", "force", "gpu-1")
	s.OnRequest(young)
	cancel()
	s.drainQueuePlacement()
	if len(f.starts) != 0 {
		t.Fatalf("younger request started before new head claim: %+v", f.starts)
	}
	if claim := s.placement.claim; claim == nil || claim.respond != head.Respond {
		t.Fatalf("claim=%+v, want new head", claim)
	}
}

func BenchmarkFIFO_PlacementDrainBlockedQueue(b *testing.B) {
	for i := 0; i < b.N; i++ {
		now := placementNow
		f := newEvictionEffects(placementFreshGPUs(now)[:1])
		cfg := placementConfig(f.fakePlacementEffects, &now, map[string]PlacementModel{"m": placementModel(20 * placementGiB), "resident": placementModel(15 * placementGiB)})
		s := NewFIFO("bench", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, f)
		if err := s.EnablePlacement(cfg); err != nil {
			b.Fatal(err)
		}
		seedEvictionResident(s, f, "resident", "resident", 15*placementGiB, 0, now)
		for n := 0; n < 128; n++ {
			s.queued = append(s.queued, reqCh("m"))
		}
		s.drainQueuePlacement()
	}
}

// A force override remains constrained by the pre-existing capacity snapshot;
// this case does not reproduce split fallback outside the selected GPU.
func TestFIFO_PlacementForceDoesNotFallBackToSplit(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	model := placementModel(20 * placementGiB)
	model.Request.Split = []int64{12 * placementGiB, 12 * placementGiB}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": model, "busy": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "busy", "busy", 20*placementGiB, 0, now)
	decision, ok := s.placementPlanForRequest(reqChWithPlacement("m", "force", "gpu-0"), "m", now)
	if !ok {
		t.Fatal("inventory unavailable")
	}
	if decision.Action == ActionLoad && (len(decision.GPUs) != 1 || decision.GPUs[0] != "gpu-0") {
		t.Fatalf("forced load escaped target or used split fallback: %+v", decision)
	}
}

func TestFIFO_PlacementCancelledBeforePlacementActionForgetsDeadline(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	s := newPlacementFIFO(t, lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, time.Minute), f)
	req := reqCh("m")
	s.reserved["m"] = 1
	s.recordPlacementDeadline(req, now)
	ctx, cancel := context.WithCancel(req.Ctx)
	cancel()
	req.Ctx = ctx
	if s.applyPlacementDecision(req, "m", Decision{Action: ActionReject}, now, false) {
		t.Fatal("cancelled request remained queued")
	}
	if len(s.placement.deadlines) != 0 {
		t.Fatalf("cancelled request deadline leaked: %d entries", len(s.placement.deadlines))
	}
}

func TestFIFO_PlacementServiceStartsPairByRequestID(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	s := newPlacementFIFO(t, placementConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}), f)
	s.placement.serviceStarts["slow"] = placementServiceStart{physical: "m", at: now.Add(-10 * time.Second)}
	s.placement.serviceStarts["fast"] = placementServiceStart{physical: "m", at: now.Add(-time.Second)}
	s.inFlight["m"], s.reserved["m"] = 2, 2
	s.OnServeDone(ServeDoneEvent{ModelID: "m", RequestID: "fast", Inference: true})
	if _, ok := s.placement.serviceStarts["fast"]; ok {
		t.Fatal("finished request start was retained")
	}
	if start, ok := s.placement.serviceStarts["slow"]; !ok || start.at != now.Add(-10*time.Second) {
		t.Fatalf("other request start was consumed: %+v/%v", start, ok)
	}
}
