package scheduler

import (
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
)

type slowAsyncEvictionEffects struct {
	*evictionEffects
	started chan struct{}
	done    chan func()
}

type heldAsyncEvictionEffects struct {
	*evictionEffects
	started chan struct{}
	done    chan func()
}

func (f *heldAsyncEvictionEffects) StopProcessesAsync(timeout time.Duration, ids []string, done func()) {
	close(f.started)
	f.done <- func() {
		f.evictionEffects.StopProcesses(timeout, ids)
		done()
	}
}

func (f *slowAsyncEvictionEffects) StopProcesses(timeout time.Duration, ids []string) {
	close(f.started)
	time.Sleep(300 * time.Millisecond)
	f.evictionEffects.StopProcesses(timeout, ids)
}

func (f *slowAsyncEvictionEffects) StopProcessesAsync(timeout time.Duration, ids []string, done func()) {
	go func() {
		close(f.started)
		time.Sleep(300 * time.Millisecond)
		f.done <- func() {
			f.evictionEffects.StopProcesses(timeout, ids)
			done()
		}
	}()
}

// evictionEffects extends the placement fake with a synchronous stop: by
// default every named process reaches StateStopped before StopProcesses
// returns, and a test can veto individual IDs or observe the call.
type evictionEffects struct {
	*fakePlacementEffects
	stopErr map[string]bool
	onStop  func()
}

func newEvictionEffects(gpus []GPU) *evictionEffects {
	return &evictionEffects{
		fakePlacementEffects: newFakePlacementEffects(gpus),
		stopErr:              map[string]bool{},
	}
}

func (f *evictionEffects) StopProcesses(timeout time.Duration, ids []string) {
	f.stops = append(f.stops, stopRec{timeout: timeout, ids: append([]string(nil), ids...)})
	if f.onStop != nil {
		f.onStop()
	}
	for _, id := range ids {
		if f.stopErr[id] {
			continue
		}
		f.setState(id, process.StateStopped)
	}
}

func newEvictionFIFO(t *testing.T, f *evictionEffects, models map[string]PlacementModel, now *time.Time, stopTimeout time.Duration) *FIFO {
	t.Helper()
	cfg := placementConfig(f.fakePlacementEffects, now, models)
	cfg.StopTimeout = stopTimeout
	s := NewFIFO("eviction-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, f)
	if err := s.EnablePlacement(cfg); err != nil {
		t.Fatalf("EnablePlacement: %v", err)
	}
	return s
}

// seedEvictionResident installs one ready, idle resident with an exact vector
// and last-activity time, as if it had been loaded and served earlier.
func seedEvictionResident(s *FIFO, f *evictionEffects, key, logical string, bytes int64, gpu int, lastActive time.Time) {
	vector := make([]int64, len(f.gpus))
	vector[gpu] = bytes
	f.setState(key, process.StateReady)
	s.placement.residents[key] = &placementResident{
		key:        key,
		logicalID:  logical,
		signature:  placementSignature(),
		vector:     vector,
		state:      InstanceReady,
		lastActive: lastActive,
	}
	s.placement.logicalByPhysical[key] = logical
}

// servePlacementLoad completes and finishes one real load so the resident's
// last-activity time is the clock value at completion (D07).
func servePlacementLoad(t *testing.T, s *FIFO, f *evictionEffects, model string) {
	t.Helper()
	s.OnRequest(reqCh(model))
	if len(f.starts) == 0 {
		t.Fatalf("no load started for %s", model)
	}
	start := f.starts[len(f.starts)-1]
	f.setState(start.model, process.StateReady)
	s.OnSwapDone(SwapDone{ModelID: start.model, Generation: start.generation, Err: nil})
	s.OnServeDone(ServeDoneEvent{ModelID: start.model})
}

// T06: two 10 GiB victims aged 60 and 30 minutes beat one 20 GiB victim aged
// 15 minutes; the exact victim set is stopped and the load then starts on the
// freed GPU with the exact vector.
func TestFIFO_PlacementEvictionLRU_T06(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"a": placementModel(10 * placementGiB),
		"b": placementModel(10 * placementGiB),
		"c": placementModel(20 * placementGiB),
		"d": placementModel(20 * placementGiB),
	}, &now, 0)

	servePlacementLoad(t, s, f, "a")
	now = now.Add(30 * time.Minute)
	servePlacementLoad(t, s, f, "b")
	now = now.Add(15 * time.Minute)
	servePlacementLoad(t, s, f, "c")
	now = now.Add(15 * time.Minute)

	for id, want := range map[string]time.Duration{"a": 60 * time.Minute, "b": 30 * time.Minute, "c": 15 * time.Minute} {
		if got := now.Sub(s.placement.residents[id].lastActive); got != want {
			t.Fatalf("victim %s age = %v, want %v", id, got, want)
		}
	}

	s.OnRequest(reqCh("d"))

	if len(f.stops) != 1 {
		t.Fatalf("got %d stop calls, want 1: %+v", len(f.stops), f.stops)
	}
	if f.stops[0].timeout != defaultPlacementStopTimeout {
		t.Errorf("stop timeout = %v, want default %v", f.stops[0].timeout, defaultPlacementStopTimeout)
	}
	if !reflect.DeepEqual(f.stops[0].ids, []string{"a", "b"}) {
		t.Errorf("stopped %v, want the two oldest GPU0 victims [a b]", f.stops[0].ids)
	}
	last := f.starts[len(f.starts)-1]
	if last.model != "d" {
		t.Fatalf("last start = %s, want d", last.model)
	}
	if last.plan.Reason != ReasonDirectSingle || !reflect.DeepEqual(last.plan.GPUs, []string{"gpu-0"}) {
		t.Errorf("post-eviction plan = %s/%v, want direct single on gpu-0", last.plan.Reason, last.plan.GPUs)
	}
	if !reflect.DeepEqual(last.plan.Vector, []int64{20 * placementGiB, 0}) {
		t.Errorf("post-eviction vector = %v, want the exact 20 GiB on gpu-0", last.plan.Vector)
	}
	for _, id := range []string{"a", "b"} {
		if _, ok := s.placement.residents[id]; ok {
			t.Errorf("victim %s still accounted after a confirmed stop", id)
		}
	}
	if _, ok := s.placement.residents["c"]; !ok {
		t.Errorf("unrelated resident c was dropped")
	}
}

func TestFIFO_PlacementSlowEvictionDoesNotBlockReadyRequest(t *testing.T) {
	now := placementNow
	base := newEvictionEffects(placementFreshGPUs(now))
	f := &slowAsyncEvictionEffects{
		evictionEffects: base,
		started:         make(chan struct{}),
		done:            make(chan func(), 1),
	}
	cfg := placementConfig(base.fakePlacementEffects, &now, map[string]PlacementModel{
		"m":     placementModel(20 * placementGiB),
		"ready": placementModel(8 * placementGiB),
	})
	s := NewFIFO("eviction-test", logmon.NewWriter(io.Discard), &stubPlanner{}, config.FifoConfig{}, nil, f)
	if err := s.EnablePlacement(cfg); err != nil {
		t.Fatal(err)
	}
	seedEvictionResident(s, base, "victim", "victim", 18*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, base, "ready", "ready", 8*placementGiB, 1, placementAgo(1))

	type event struct {
		req  HandlerReq
		done func()
	}
	events := make(chan event)
	processed := make(chan string, 3)
	stopLoop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopLoop:
				return
			case ev := <-events:
				if ev.done != nil {
					ev.done()
					processed <- "done"
				} else {
					s.OnRequest(ev.req)
					processed <- ev.req.Model
				}
			case done := <-f.done:
				done()
				processed <- "done"
			}
		}
	}()
	defer close(stopLoop)

	start := time.Now()
	events <- event{req: reqCh("m")}
	select {
	case got := <-processed:
		if got != "m" {
			t.Fatalf("processed event %q, want eviction request", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("eviction request blocked the serialized loop during process stop")
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("eviction request took %v during a 300ms stop", elapsed)
	}
	select {
	case <-f.started:
	case <-time.After(time.Second):
		t.Fatal("slow stop did not start")
	}
	start = time.Now()
	events <- event{req: reqCh("ready")}
	select {
	case got := <-processed:
		if got != "ready" {
			t.Fatalf("processed event %q, want ready request", got)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("ready-model request waited behind process stop")
	}
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("ready-model request took %v during a 300ms stop", elapsed)
	}
	select {
	case <-processed:
	case <-time.After(time.Second):
		t.Fatal("eviction completion event was not processed")
	}
}

func TestFIFO_PlacementPendingEvictionBlocksVictimDispatch(t *testing.T) {
	now := placementNow
	base := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, base, map[string]PlacementModel{
		"m": placementModel(20 * placementGiB),
		"x": placementModel(20 * placementGiB),
	}, &now, 0)
	held := &heldAsyncEvictionEffects{
		evictionEffects: base,
		started:         make(chan struct{}),
		done:            make(chan func(), 1),
	}
	s.placement.effects = held
	seedEvictionResident(s, base, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, base, "y", "y", 20*placementGiB, 1, placementAgo(10))

	s.OnRequest(reqCh("m"))
	<-held.started

	victimRequest := reqCh("x")
	s.OnRequest(victimRequest)
	if got := base.served("x"); got != 0 {
		t.Fatalf("victim request dispatched to stopping instance %d times", got)
	}
	if !s.queuedPlacementRequestExists(victimRequest) {
		t.Fatal("request for the pending eviction victim was not queued")
	}
}

func TestFIFO_PlacementEvictionChecksDeadlineAfterStop(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	f.onStop = func() { now = now.Add(2 * time.Second) }
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	s.placement.cfg.QueueTimeout = time.Second
	seedEvictionResident(s, f, "victim", "victim", 18*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "other-victim", "other-victim", 18*placementGiB, 1, placementAgo(30))

	req := reqCh("m")
	s.OnRequest(req)
	if len(f.starts) != 0 {
		t.Fatalf("expired waiter started a load after stop: %+v", f.starts)
	}
	if s.reserved["m"] != 0 || s.queuedPlacementRequestExists(req) {
		t.Fatalf("expired waiter retained admission state: reserved=%d queued=%v", s.reserved["m"], s.queuedPlacementRequestExists(req))
	}
}

func TestFIFO_PlacementEvictionRetriesWhenAccountingRecovers(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	f.stopConfirms = true
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "victim", "victim", 18*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "other-victim", "other-victim", 18*placementGiB, 1, placementAgo(30))
	f.onStop = func() { f.setState("unaccounted", process.StateReady) }

	s.OnRequest(reqCh("m"))
	if !s.placement.unaccounted || len(s.queued) != 1 || len(f.starts) != 0 {
		t.Fatalf("setup after eviction: unaccounted=%v queued=%d starts=%d", s.placement.unaccounted, len(s.queued), len(f.starts))
	}
	delay, ok := s.NextPlacementDelay()
	if !ok || delay <= 0 {
		t.Fatalf("blocked queue has no retry timer: delay=%v scheduled=%v", delay, ok)
	}
	delete(f.states, "unaccounted")
	now = now.Add(delay)
	s.OnPlacementTimer()
	if len(f.starts) != 1 || f.starts[0].model != "m" {
		t.Fatalf("queued request did not retry after accounting recovered: %+v", f.starts)
	}
}

func TestFIFO_PlacementEvictionPreservesContextOverride(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"a": placementModel(10 * placementGiB),
		"b": placementModel(10 * placementGiB),
		"c": placementModel(20 * placementGiB),
		"d": placementModel(20 * placementGiB),
	}, &now, 0)

	servePlacementLoad(t, s, f, "a")
	servePlacementLoad(t, s, f, "b")
	servePlacementLoad(t, s, f, "c")
	request := reqCh("d")
	request.ContextTokens = 65536
	s.OnRequest(request)

	if got := len(f.stops); got == 0 {
		t.Fatal("expected the context override request to evict a resident")
	}
	start := f.starts[len(f.starts)-1]
	if start.plan.Context != 65536 {
		t.Fatalf("eviction start context = %d, want 65536", start.plan.Context)
	}
	resident := s.placement.residents["d"]
	if resident == nil || resident.signature.Context != 65536 {
		t.Fatalf("resident context = %+v, want 65536", resident)
	}
}

// The stop wait is bounded by PlacementConfig.StopTimeout when set.
func TestFIFO_PlacementEvictionStopTimeout(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 3*time.Second)
	seedEvictionResident(s, f, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(10))

	s.OnRequest(reqCh("m"))

	if len(f.stops) != 1 || f.stops[0].timeout != 3*time.Second {
		t.Fatalf("stop timeout = %+v, want one call with 3s", f.stops)
	}
}

// A victim that does not stop resolves the request with one controlled error,
// releases its admitted slot exactly once, starts nothing, and keeps the
// unstopped victim out of reuse until it is confirmed stopped.
func TestFIFO_PlacementEvictionStopFailure(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	f.stopErr["x"] = true
	s := newEvictionFIFO(t, f, map[string]PlacementModel{
		"m": placementModel(20 * placementGiB),
		"x": placementModel(20 * placementGiB),
	}, &now, 0)
	seedEvictionResident(s, f, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(10))

	blocked := reqCh("m")
	s.OnRequest(blocked)

	if len(f.starts) != 0 {
		t.Fatalf("load started while a victim was uncertain: %+v", f.starts)
	}
	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"x"}) {
		t.Fatalf("stops = %+v, want one stop of x", f.stops)
	}
	if f.errored("m") != 1 {
		t.Errorf("got %d controlled errors for m, want 1: %+v", f.errored("m"), f.grants)
	}
	if len(s.reserved) != 0 {
		t.Errorf("admitted slot not released exactly once: %v", s.reserved)
	}
	if resident := s.placement.residents["x"]; resident == nil || resident.state != InstanceSaturated {
		t.Errorf("unstopped victim x must stay accounted and be unusable: %+v", resident)
	}
	if _, ok := s.placement.residents["y"]; !ok {
		t.Errorf("unrelated resident y was dropped")
	}

	reuse := reqCh("x")
	s.OnRequest(reuse)
	if f.served("x") != 0 {
		t.Errorf("unstopped victim was reused: %+v", f.grants)
	}
	if len(s.queued) != 1 || s.queued[0].Respond != reuse.Respond {
		t.Errorf("request for the uncertain victim was not queued: %v", s.queued)
	}
}

// Every planned victim key is revalidated against the fresh snapshot: active,
// protected, committed, non-ready, process-not-ready, unknown and externally
// pressured plans stop nothing.
func TestFIFO_PlacementEvictionRevalidatesVictims(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *FIFO, f *evictionEffects)
	}{
		{"active", func(s *FIFO, _ *evictionEffects) { s.inFlight["x"] = 1 }},
		{"protected", func(s *FIFO, _ *evictionEffects) { s.placement.residents["x"].protected = true }},
		{"committed", func(s *FIFO, _ *evictionEffects) { s.placement.residents["x"].committed = true }},
		{"resident not ready", func(s *FIFO, _ *evictionEffects) { s.placement.residents["x"].state = InstanceSaturated }},
		{"process not ready", func(_ *FIFO, f *evictionEffects) { f.setState("x", process.StateStarting) }},
		{"unknown victim", func(s *FIFO, f *evictionEffects) {
			delete(s.placement.residents, "x")
			delete(s.placement.logicalByPhysical, "x")
			delete(f.states, "x")
		}},
		{"external pressure", func(_ *FIFO, f *evictionEffects) { f.gpus[0].External = 5 * placementGiB }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := placementNow
			f := newEvictionEffects(placementFreshGPUs(now))
			s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
			seedEvictionResident(s, f, "x", "x", 10*placementGiB, 0, placementAgo(30))
			seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(10))

			decision := s.placementPlanForTest(t, "m")
			if decision.Reason != ReasonEvictSingle || len(decision.Victims) != 1 || decision.Victims[0].Instance != "x" {
				t.Fatalf("setup plan = %s victims %+v, want evict single x", decision.Reason, decision.Victims)
			}

			tc.mutate(s, f)

			if queued := s.applyPlacementEviction(req("m"), "m", decision, now); !queued {
				t.Errorf("stale plan was executed instead of queued")
			}
			if len(f.stops) != 0 {
				t.Errorf("stopped victims despite revalidation failure: %+v", f.stops)
			}
		})
	}
}

func TestFIFO_PlacementEvictionTerminalRejectionSettlesRequest(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	req := reqCh("m")
	req.RequestID, req.Revision = "eviction-rejected", 1
	s.reserved["m"] = 1
	s.recordPlacementDeadline(req, now)
	s.placement.manualRequests[req.RequestID] = ManualRequestStatus{ID: req.RequestID, Revision: 1, State: "pending"}
	s.startAfterPlacementEviction(req, "m", Decision{Action: ActionReject, Detail: "no destination"}, now)
	if len(s.placement.deadlines) != 0 {
		t.Fatalf("terminal rejection retained deadline: %d entries", len(s.placement.deadlines))
	}
	if got := s.placement.manualRequests[req.RequestID].State; got != "error" {
		t.Fatalf("manual state = %q, want error", got)
	}
}

// No partial eviction: when one victim of a multi-victim plan is no longer
// eligible, none of the others are stopped either.
func TestFIFO_PlacementEvictionNoPartial(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "a", "a", 10*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "b", "b", 10*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "c", "c", 20*placementGiB, 1, placementAgo(15))

	decision := s.placementPlanForTest(t, "m")
	if len(decision.Victims) != 2 {
		t.Fatalf("setup victims = %+v, want the two GPU0 residents", decision.Victims)
	}
	s.placement.residents["b"].protected = true

	if queued := s.applyPlacementEviction(req("m"), "m", decision, now); !queued {
		t.Errorf("partially viable plan was executed")
	}
	if len(f.stops) != 0 {
		t.Errorf("stopped a subset of the rejected plan: %+v", f.stops)
	}
	for _, id := range []string{"a", "b"} {
		if resident := s.placement.residents[id]; resident == nil || resident.state != InstanceReady {
			t.Errorf("resident %s mutated by a rejected plan: %+v", id, resident)
		}
	}
}

// T04: the Evictions advisory is not trusted. After a rival claim commits the
// advised victim, admission recomputes and stops the other GPU's victim.
func TestFIFO_PlacementEvictionAdvisoryRecompute_T04(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(10))
	f.setState("m", process.StateStopped)

	advisory := s.Evictions([]string{"m"})
	if eviction := advisory["m"]; !reflect.DeepEqual(eviction.Models, []string{"x"}) {
		t.Fatalf("advisory victims = %v, want [x]", eviction.Models)
	}
	if len(f.stops) != 0 || len(f.starts) != 0 {
		t.Fatalf("advisory caused side effects: stops=%+v starts=%+v", f.stops, f.starts)
	}

	// A rival load commits x between the query and this admission.
	s.placement.residents["x"].committed = true

	s.OnRequest(reqCh("m"))

	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"y"}) {
		t.Fatalf("stops = %+v, want the recomputed victim y", f.stops)
	}
	if last := f.starts[len(f.starts)-1]; last.model != "m" || !reflect.DeepEqual(last.plan.GPUs, []string{"gpu-1"}) {
		t.Errorf("start = %s on %v, want m on gpu-1", last.model, last.plan.GPUs)
	}
}

// T07: the oldest resident is excluded when it is active or protected, and the
// viable alternative GPU is used instead.
func TestFIFO_PlacementEvictionIneligibleVictim_T07(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *FIFO)
	}{
		{"protected", func(s *FIFO) { s.placement.residents["x"].protected = true }},
		{"active", func(s *FIFO) { s.inFlight["x"] = 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := placementNow
			f := newEvictionEffects(placementFreshGPUs(now))
			s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
			seedEvictionResident(s, f, "x", "x", 10*placementGiB, 0, placementAgo(60))
			seedEvictionResident(s, f, "z", "z", 10*placementGiB, 0, placementAgo(30))
			seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(15))

			tc.mutate(s)
			s.OnRequest(reqCh("m"))

			if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"y"}) {
				t.Fatalf("stops = %+v, want only the viable GPU1 victim y", f.stops)
			}
		})
	}
}

// T08: GPU0's eligible victims cannot free enough, so nothing there is stopped
// and the sufficient GPU1 plan is used.
func TestFIFO_PlacementEvictionInsufficientRelease_T08(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "small", "small", 5*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "pinned", "pinned", 10*placementGiB, 0, placementAgo(30))
	s.placement.residents["pinned"].protected = true
	seedEvictionResident(s, f, "roomy", "roomy", 20*placementGiB, 1, placementAgo(15))

	s.OnRequest(reqCh("m"))

	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"roomy"}) {
		t.Fatalf("stops = %+v, want only roomy; GPU0 must not be partially stopped", f.stops)
	}
	if _, ok := s.placement.residents["small"]; !ok {
		t.Errorf("GPU0 resident was stopped by an insufficient plan")
	}
}

// External pressure that appears after the victims stopped blocks the start:
// the request is queued, and starts only after a later drain sees fresh room.
func TestFIFO_PlacementEvictionPressureAfterStop(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	f.onStop = func() { f.gpus[0].External = 23 * placementGiB }
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "y", "y", 20*placementGiB, 1, placementAgo(10))

	s.OnRequest(reqCh("m"))

	if len(f.starts) != 0 {
		t.Fatalf("load started while fresh pressure made the plan uncertain: %+v", f.starts)
	}
	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"x"}) {
		t.Fatalf("stops = %+v, want x", f.stops)
	}
	if len(s.queued) != 1 || s.reserved["m"] != 1 {
		t.Errorf("request not kept queued with its slot: queue=%d reserved=%d", len(s.queued), s.reserved["m"])
	}

	f.gpus[0].External = 0
	s.drainQueuePlacement()

	if len(f.starts) != 1 || f.starts[0].model != "m" {
		t.Fatalf("starts after fresh room = %+v, want one load of m", f.starts)
	}
	if !reflect.DeepEqual(f.starts[0].plan.GPUs, []string{"gpu-0"}) {
		t.Errorf("post-drain GPUs = %v, want gpu-0", f.starts[0].plan.GPUs)
	}
}

// Eviction is never used to create a replica of an already resident model.
func TestFIFO_PlacementEvictionNeverReplicates(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, &now, 0)
	seedEvictionResident(s, f, "x", "x", 20*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "m", "m", 10*placementGiB, 1, placementAgo(5))

	decision := Decision{
		Action:  ActionLoad,
		Reason:  ReasonEvictSingle,
		GPUs:    []string{"gpu-0"},
		Vector:  []int64{10 * placementGiB, 0},
		Victims: []Victim{{Instance: "x", LogicalID: "x", Vector: []int64{20 * placementGiB, 0}}},
	}
	if queued := s.applyPlacementEviction(req("m"), "m", decision, now); !queued {
		t.Errorf("replica eviction was executed")
	}
	if len(f.stops) != 0 {
		t.Errorf("stopped a victim to replicate: %+v", f.stops)
	}
}

// placementPlanForTest is the production plan path with a readable failure.
func (s *FIFO) placementPlanForTest(t *testing.T, canonical string) Decision {
	t.Helper()
	decision, ok := s.placementPlan(canonical, s.placement.cfg.Clock())
	if !ok {
		t.Fatalf("placement plan for %s failed on a valid inventory", canonical)
	}
	return decision
}

// T15: a ready idle dual instance is one victim. Evicting it for an individual
// load stops the whole process once and reconciles both GPUs, never one half.
func TestFIFO_PlacementDualVictimEvictedWhole_T15(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"m": placementModel(20 * placementGiB)}, &now, 0)

	dualVector := []int64{12 * placementGiB, 12 * placementGiB}
	f.setState("dual", process.StateReady)
	s.placement.residents["dual"] = &placementResident{
		key: "dual", logicalID: "dual", signature: placementSignature(),
		vector: append([]int64(nil), dualVector...), state: InstanceReady, lastActive: placementAgo(30),
	}
	s.placement.logicalByPhysical["dual"] = "dual"

	s.OnRequest(reqCh("m"))

	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"dual"}) {
		t.Fatalf("stops = %+v, want the whole dual process stopped exactly once", f.stops)
	}
	if _, ok := s.placement.residents["dual"]; ok {
		t.Errorf("dual victim still accounted after a confirmed stop")
	}
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}
	if !reflect.DeepEqual(f.starts[0].plan.Vector, []int64{20 * placementGiB, 0}) {
		t.Errorf("vector = %v, want the individual 20 GiB on gpu-0", f.starts[0].plan.Vector)
	}

	snapshot, ok := s.placementSnapshot()
	if !ok {
		t.Fatal("snapshot failed on a valid inventory")
	}
	_, avail := placementResources(snapshot)
	if avail[0] != 3*placementGiB || avail[1] != 23*placementGiB {
		t.Errorf("available after eviction = %v, want [3 23] GiB: both halves of the dual victim must be released", avail)
	}
}

// T16: a split plan with victims stops every exact whole victim, confirms all
// of them, replans, and then launches the complete dual vector exactly once.
func TestFIFO_PlacementSplitEvictionStartsOneDual_T16(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	split := []int64{20 * placementGiB, 20 * placementGiB}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"big": placementSplitModel(split)}, &now, 0)
	seedEvictionResident(s, f, "v0", "v0", 12*placementGiB, 0, placementAgo(60))
	seedEvictionResident(s, f, "v1", "v1", 12*placementGiB, 1, placementAgo(30))

	s.OnRequest(reqCh("big"))

	if len(f.stops) != 1 || !reflect.DeepEqual(f.stops[0].ids, []string{"v0", "v1"}) {
		t.Fatalf("stops = %+v, want one call stopping both whole victims", f.stops)
	}
	for _, id := range []string{"v0", "v1"} {
		if _, ok := s.placement.residents[id]; ok {
			t.Errorf("victim %s still accounted after a confirmed stop", id)
		}
	}
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want exactly one dual launch", len(f.starts))
	}
	start := f.starts[0]
	if start.model != "big" || start.plan.Reason != ReasonDirectSplit {
		t.Fatalf("start = %s/%s, want big/%s after the victims stopped", start.model, start.plan.Reason, ReasonDirectSplit)
	}
	if !reflect.DeepEqual(start.plan.Vector, split) {
		t.Errorf("launched vector = %v, want the complete %v", start.plan.Vector, split)
	}
	if !reflect.DeepEqual(start.plan.GPUs, []string{"gpu-0", "gpu-1"}) {
		t.Errorf("launched GPUs = %v, want both", start.plan.GPUs)
	}
	if len(start.plan.Victims) != 0 {
		t.Errorf("post-eviction plan still carries victims: %+v", start.plan.Victims)
	}
	resident := s.placement.residents["big"]
	if resident == nil || !resident.committed || !reflect.DeepEqual(resident.vector, split) {
		t.Fatalf("resident = %+v, want one committed full vector", resident)
	}
}

// A split eviction plan is rejected as a whole when any one victim stopped
// being eligible: no subset is stopped.
func TestFIFO_PlacementSplitEvictionRevalidatesVictims(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(s *FIFO, f *evictionEffects)
	}{
		{"active victim", func(s *FIFO, _ *evictionEffects) { s.inFlight["v0"] = 1 }},
		{"protected victim", func(s *FIFO, _ *evictionEffects) { s.placement.residents["v1"].protected = true }},
		{"committed victim", func(s *FIFO, _ *evictionEffects) { s.placement.residents["v0"].committed = true }},
		{"resident not ready", func(s *FIFO, _ *evictionEffects) { s.placement.residents["v1"].state = InstanceSaturated }},
		{"process not ready", func(_ *FIFO, f *evictionEffects) { f.setState("v0", process.StateStarting) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := placementNow
			f := newEvictionEffects(placementFreshGPUs(now))
			split := []int64{20 * placementGiB, 20 * placementGiB}
			s := newEvictionFIFO(t, f, map[string]PlacementModel{"big": placementSplitModel(split)}, &now, 0)
			seedEvictionResident(s, f, "v0", "v0", 12*placementGiB, 0, placementAgo(60))
			seedEvictionResident(s, f, "v1", "v1", 12*placementGiB, 1, placementAgo(30))

			decision := s.placementPlanForTest(t, "big")
			if decision.Reason != ReasonEvictSplit || len(decision.Victims) != 2 {
				t.Fatalf("setup plan = %s victims %+v, want a two-victim split eviction", decision.Reason, decision.Victims)
			}

			tc.mutate(s, f)

			if queued := s.applyPlacementEviction(req("big"), "big", decision, now); !queued {
				t.Errorf("stale split plan was executed instead of queued")
			}
			if len(f.stops) != 0 {
				t.Errorf("stopped a subset of the rejected plan: %+v", f.stops)
			}
			if len(f.starts) != 0 {
				t.Errorf("started after a rejected plan: %+v", f.starts)
			}
		})
	}
}

// Eviction is never used to create a second copy of a logical model, split or
// single.
func TestFIFO_PlacementSplitEvictionNeverReplicates(t *testing.T) {
	now := placementNow
	f := newEvictionEffects(placementFreshGPUs(now))
	split := []int64{10 * placementGiB, 10 * placementGiB}
	s := newEvictionFIFO(t, f, map[string]PlacementModel{"big": placementSplitModel(split)}, &now, 0)
	f.setState("big", process.StateReady)
	s.placement.residents["big"] = &placementResident{
		key: "big", logicalID: "big", signature: placementSignature(),
		vector: []int64{10 * placementGiB, 0}, state: InstanceReady, lastActive: placementAgo(5),
	}
	s.placement.logicalByPhysical["big"] = "big"
	seedEvictionResident(s, f, "x", "x", 12*placementGiB, 0, placementAgo(30))
	seedEvictionResident(s, f, "y", "y", 12*placementGiB, 1, placementAgo(30))

	decision := Decision{
		Action: ActionLoad, Reason: ReasonEvictSplit,
		GPUs:   []string{"gpu-0", "gpu-1"},
		Vector: split,
		Victims: []Victim{
			{Instance: "x", LogicalID: "x", Vector: []int64{12 * placementGiB, 0}},
			{Instance: "y", LogicalID: "y", Vector: []int64{0, 12 * placementGiB}},
		},
	}
	if queued := s.applyPlacementEviction(req("big"), "big", decision, now); !queued {
		t.Errorf("split eviction for a second copy was executed")
	}
	if len(f.stops) != 0 {
		t.Errorf("stopped victims to replicate: %+v", f.stops)
	}
}

func copyPlacementDecision(decision Decision) Decision {
	out := decision
	out.GPUs = append([]string(nil), decision.GPUs...)
	out.Vector = append([]int64(nil), decision.Vector...)
	out.Victims = append([]Victim(nil), decision.Victims...)
	for i := range out.Victims {
		out.Victims[i].Vector = append([]int64(nil), decision.Victims[i].Vector...)
	}
	return out
}

// sameEvictionPlan must compare the complete vector, the exact GPU UUIDs in
// order and the exact victim set for single and split plans.
func TestSameEvictionPlan_ExactVectorsAndVictims(t *testing.T) {
	victims := []Victim{
		{Instance: "v0", LogicalID: "v0", Vector: []int64{12 * placementGiB, 0}},
		{Instance: "v1", LogicalID: "v1", Vector: []int64{0, 12 * placementGiB}},
	}
	split := Decision{
		Action: ActionLoad, Reason: ReasonEvictSplit,
		GPUs:    []string{"gpu-0", "gpu-1"},
		Vector:  []int64{20 * placementGiB, 20 * placementGiB},
		Victims: append([]Victim(nil), victims...),
	}

	reordered := copyPlacementDecision(split)
	reordered.Victims = []Victim{victims[1], victims[0]}
	if !sameEvictionPlan(split, reordered) {
		t.Errorf("the same victim set in another order must compare equal")
	}

	cases := []struct {
		name   string
		mutate func(*Decision)
		want   bool
	}{
		{"identical", func(*Decision) {}, true},
		{"gpu order", func(d *Decision) { d.GPUs = []string{"gpu-1", "gpu-0"} }, false},
		{"gpu missing", func(d *Decision) { d.GPUs = d.GPUs[:1] }, false},
		{"vector", func(d *Decision) { d.Vector[1] = 19 * placementGiB }, false},
		{"context", func(d *Decision) { d.Context = 65536 }, false},
		{"victim vector", func(d *Decision) { d.Victims[0].Vector[0] = 11 * placementGiB }, false},
		{"victim logical", func(d *Decision) { d.Victims[1].LogicalID = "other" }, false},
		{"victim key", func(d *Decision) { d.Victims[1].Instance = "other" }, false},
		{"missing victim", func(d *Decision) { d.Victims = d.Victims[:1] }, false},
		{"extra victim", func(d *Decision) {
			d.Victims = append(d.Victims, Victim{Instance: "v2", LogicalID: "v2", Vector: []int64{placementGiB, 0}})
		}, false},
		{"duplicate victim", func(d *Decision) { d.Victims = []Victim{d.Victims[0], d.Victims[0]} }, false},
		{"reason", func(d *Decision) { d.Reason = ReasonEvictSingle }, false},
		{"direct reason", func(d *Decision) { d.Reason = ReasonDirectSplit }, false},
		{"action", func(d *Decision) { d.Action = ActionWait }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fresh := copyPlacementDecision(split)
			tc.mutate(&fresh)
			if got := sameEvictionPlan(split, fresh); got != tc.want {
				t.Errorf("sameEvictionPlan = %t, want %t", got, tc.want)
			}
		})
	}

	single := Decision{
		Action: ActionLoad, Reason: ReasonEvictSingle,
		GPUs:    []string{"gpu-0"},
		Vector:  []int64{20 * placementGiB, 0},
		Victims: []Victim{{Instance: "x", LogicalID: "x", Vector: []int64{20 * placementGiB, 0}}},
	}
	if !sameEvictionPlan(single, copyPlacementDecision(single)) {
		t.Errorf("identical single-GPU plans must compare equal")
	}
	changed := copyPlacementDecision(single)
	changed.Vector[0] = 21 * placementGiB
	if sameEvictionPlan(single, changed) {
		t.Errorf("single-GPU plans with different vectors must not compare equal")
	}
}

// sameVictims requires exact set cardinality on both sides: empty, duplicate,
// missing, extra, or differing victim entries never compare equal.
func TestSameVictims_ExactSetCardinality(t *testing.T) {
	v0 := Victim{Instance: "v0", LogicalID: "v0", Vector: []int64{12 * placementGiB, 0}}
	v1 := Victim{Instance: "v1", LogicalID: "v1", Vector: []int64{0, 12 * placementGiB}}
	cases := []struct {
		name string
		a, b []Victim
		want bool
	}{
		{"same set reordered", []Victim{v0, v1}, []Victim{v1, v0}, true},
		{"duplicate in b", []Victim{v0, v1}, []Victim{v0, v0}, false},
		{"duplicate in a", []Victim{v0, v0}, []Victim{v0, v1}, false},
		{"both empty", nil, nil, false},
		{"missing in b", []Victim{v0, v1}, []Victim{v0}, false},
		{"extra in b", []Victim{v0}, []Victim{v0, v1}, false},
		{"differing logical ID", []Victim{v0}, []Victim{{Instance: "v0", LogicalID: "other", Vector: v0.Vector}}, false},
		{"differing vector", []Victim{v0}, []Victim{{Instance: "v0", LogicalID: "v0", Vector: []int64{0, 12 * placementGiB}}}, false},
		{"empty instance", []Victim{{LogicalID: "v0"}}, []Victim{{LogicalID: "v0"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameVictims(tc.a, tc.b); got != tc.want {
				t.Errorf("sameVictims = %t, want %t", got, tc.want)
			}
		})
	}
}
