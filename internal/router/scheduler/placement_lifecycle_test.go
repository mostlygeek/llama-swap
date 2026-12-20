package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// These tests drive placement deadlines and TTL synchronously with the
// injected clock: no sleeps, no real GPU, process or network. The router only
// owns the stoppable timer; the scheduler decides what it is for.

func lifecycleConfig(f *fakePlacementEffects, now *time.Time, models map[string]PlacementModel, queueTimeout time.Duration) PlacementConfig {
	cfg := placementConfig(f, now, models)
	cfg.QueueTimeout = queueTimeout
	return cfg
}

func ttlModel(single int64, ttl time.Duration) PlacementModel {
	model := placementModel(single)
	model.TTL = ttl
	return model
}

func timeoutGrants(f *fakePlacementEffects) []placementGrant {
	var out []placementGrant
	for _, grant := range f.grants {
		var timeout PlacementTimeoutError
		if errors.As(grant.err, &timeout) {
			out = append(out, grant)
		}
	}
	return out
}

func oneGPU(giB int64) []GPU {
	return []GPU{{UUID: "gpu-0", Rank: 0, Capacity: giB * placementGiB, Margin: placementGiB}}
}

// A queued waiter is resolved once at its deadline with a controlled timeout,
// its logical slot is released, and the committed load of the other model
// keeps its reservation.
func TestFIFO_PlacementQueueDeadline_TimesOutQueuedWaiter(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(20 * placementGiB),
		"b": placementModel(20 * placementGiB),
	}, 30*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("a"))
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want the first load", len(f.starts))
	}
	b := reqCh("b")
	s.OnRequest(b)
	if len(s.queued) != 1 {
		t.Fatalf("b not queued behind a's committed load: %v", s.queued)
	}

	if delay, ok := s.NextPlacementDelay(); !ok || delay != 30*time.Second {
		t.Fatalf("next delay = %v/%v, want 30s", delay, ok)
	}

	now = now.Add(29 * time.Second)
	f.setState("a", process.StateReady)
	s.OnSwapDone(f.done("a", nil))
	if len(s.queued) != 1 {
		t.Fatalf("b expired before its deadline")
	}

	now = now.Add(time.Second)
	s.OnPlacementTimer()
	if len(s.queued) != 0 {
		t.Errorf("expired waiter still queued: %v", s.queued)
	}
	if s.reserved["b"] != 0 {
		t.Errorf("reserved[b] = %d after timeout, want 0", s.reserved["b"])
	}
	timeouts := timeoutGrants(f)
	if len(timeouts) != 1 || timeouts[0].req.Respond != b.Respond {
		t.Fatalf("want exactly one timeout for b, got %+v", f.grants)
	}
	if f.served("b") != 0 {
		t.Errorf("expired waiter was served")
	}
	if resident := s.placement.residents["a"]; resident == nil {
		t.Errorf("resident a lost by b's timeout")
	}
	if _, ok := s.NextPlacementDelay(); ok {
		t.Errorf("deadline or TTL still scheduled after timeout")
	}
}

func TestPlacementTimeoutErrorNamesOccupyingModels(t *testing.T) {
	err := PlacementTimeoutError{Model: "waiting", Timeout: 30 * time.Second, Occupying: []string{"busy-a", "busy-b"}}
	want := "placement queue timeout for waiting after 30s; GPU capacity was occupied by busy-a, busy-b"
	if got := err.Error(); got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

func TestFIFO_PlacementDemandRetentionAgesWithoutQueueDeadline(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(8 * placementGiB)}, 0)
	cfg.EvictionPolicy = "demand"
	s := newPlacementFIFO(t, cfg, f)
	req := reqCh("m")
	s.placement.arrivals[req.Respond] = now
	s.queued = []HandlerReq{req}

	now = now.Add(59 * time.Second)
	if age := s.placementWaitAge(req, now); age != 59*time.Second {
		t.Fatalf("wait age=%s, want 59s", age)
	}
	if delay, ok := s.NextPlacementDelay(); !ok || delay != time.Second {
		t.Fatalf("next delay=%s/%t, want 1s", delay, ok)
	}
	now = now.Add(time.Second)
	if age := s.placementWaitAge(req, now); age != placementDemandRetentionWindow {
		t.Fatalf("wait age=%s, want 60s", age)
	}
}

// The deadline covers loading: a waiter that is already part of an active load
// times out there, but the load and its committed resident survive.
func TestFIFO_PlacementQueueDeadline_SpansLoading(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, 10*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	if len(f.starts) != 1 {
		t.Fatalf("got %d starts, want 1", len(f.starts))
	}

	now = now.Add(10 * time.Second)
	s.OnPlacementTimer()

	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after loading timeout, want 0", s.reserved["m"])
	}
	sw, ok := s.active["m"]
	if !ok || len(sw.waiters) != 0 {
		t.Fatalf("active load not kept with empty waiters: %+v", sw)
	}
	if resident := s.placement.residents["m"]; resident == nil || !resident.committed {
		t.Fatalf("loading reservation freed by timeout: %+v", resident)
	}
	if f.errored("m") != 1 || f.served("m") != 0 {
		t.Errorf("want one timeout and no serve, got %+v", f.grants)
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 0 {
		t.Errorf("late completion served an expired waiter")
	}
	if f.errored("m") != 1 {
		t.Errorf("late completion resolved the waiter twice: %+v", f.grants)
	}
	if resident := s.placement.residents["m"]; resident == nil || resident.committed {
		t.Errorf("completed resident not tracked as ready: %+v", resident)
	}
}

// A delayed timer must not allow a grant: the completion itself checks the
// deadline before serving.
func TestFIFO_PlacementQueueDeadline_NoGrantAfterDeadline(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, 10*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	now = now.Add(11 * time.Second)

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))

	if f.served("m") != 0 {
		t.Errorf("granted after the deadline without the timer running")
	}
	if len(timeoutGrants(f)) != 1 {
		t.Errorf("want one timeout, got %+v", f.grants)
	}
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("reserved=%d inFlight=%d after timeout, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
}

// Replanning does not extend a deadline: the request expires at admission plus
// the configured timeout even after another drain.
func TestFIFO_PlacementQueueDeadline_NotResetByReplan(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(20 * placementGiB),
		"b": placementModel(20 * placementGiB),
	}, 30*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("a"))
	s.OnRequest(reqCh("b"))

	now = now.Add(20 * time.Second)
	f.setState("a", process.StateReady)
	s.OnSwapDone(f.done("a", nil))
	s.drainQueuePlacement()
	if len(s.queued) != 1 {
		t.Fatalf("b should still be queued, got %v", s.queued)
	}

	now = now.Add(10 * time.Second)
	s.OnPlacementTimer()
	if len(s.queued) != 0 {
		t.Errorf("deadline was extended by a replan: %v", s.queued)
	}
	if len(timeoutGrants(f)) != 1 {
		t.Errorf("want one timeout at the original deadline, got %+v", f.grants)
	}
}

// Two waiters on one load have independent deadlines: the older one expires,
// the younger one keeps its slot and is served when the load completes.
func TestFIFO_PlacementQueueDeadline_PerWaiter(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, 30*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	first := reqCh("m")
	s.OnRequest(first)
	now = now.Add(15 * time.Second)
	second := reqCh("m")
	s.OnRequest(second)
	if sw := s.active["m"]; sw == nil || len(sw.waiters) != 2 {
		t.Fatalf("second request did not join the load: %+v", sw)
	}

	now = now.Add(15 * time.Second)
	s.OnPlacementTimer()
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d, want the younger waiter's slot only", s.reserved["m"])
	}
	timeouts := timeoutGrants(f)
	if len(timeouts) != 1 || timeouts[0].req.Respond != first.Respond {
		t.Fatalf("want the older waiter timed out once, got %+v", f.grants)
	}

	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	if f.served("m") != 1 {
		t.Errorf("younger waiter not served after load completion: %+v", f.grants)
	}
	if len(timeoutGrants(f)) != 1 {
		t.Errorf("younger waiter was timed out too: %+v", f.grants)
	}
}

// Cancelling a request removes its deadline, so no timer stays armed and no
// timeout is granted later.
func TestFIFO_PlacementQueueDeadline_CancelRemovesDeadline(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(20 * placementGiB),
		"b": placementModel(20 * placementGiB),
	}, 30*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("a"))
	f.setState("a", process.StateReady)
	s.OnSwapDone(f.done("a", nil))

	b := reqCh("b")
	s.OnRequest(b)
	s.OnCancel(b)

	if len(s.placement.deadlines) != 0 {
		t.Errorf("deadline retained after cancel: %v", s.placement.deadlines)
	}
	if _, ok := s.NextPlacementDelay(); ok {
		t.Errorf("timer still armed after cancel")
	}
	now = now.Add(time.Minute)
	s.OnPlacementTimer()
	if len(timeoutGrants(f)) != 0 {
		t.Errorf("cancelled waiter got a timeout: %+v", f.grants)
	}
	if s.reserved["b"] != 0 {
		t.Errorf("reserved[b] = %d after cancel, want 0", s.reserved["b"])
	}
}

// A caller whose context is done without an OnCancel event is released once at
// its deadline and never granted an error or service.
func TestFIFO_PlacementQueueDeadline_CancelledContextIsReleasedOnce(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{
		"a": placementModel(20 * placementGiB),
		"b": placementModel(20 * placementGiB),
	}, 10*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("a"))
	f.setState("a", process.StateReady)
	s.OnSwapDone(f.done("a", nil))

	ctx, cancel := context.WithCancel(context.Background())
	dead := reqChWithCtx("b", ctx)
	s.OnRequest(dead)
	cancel()

	now = now.Add(10 * time.Second)
	s.OnPlacementTimer()
	if s.reserved["b"] != 0 {
		t.Errorf("reserved[b] = %d, want 0", s.reserved["b"])
	}
	for _, grant := range f.grants {
		if grant.req.Respond == dead.Respond {
			t.Errorf("cancelled caller got a grant: %+v", grant)
		}
	}
	if len(s.queued) != 0 {
		t.Errorf("cancelled caller left queued: %v", s.queued)
	}
}

// An expired waiter whose load then fails is resolved by the timeout exactly
// once; the failed resident is rolled back to stopped.
func TestFIFO_PlacementQueueDeadline_LoadFailureRollback(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{"m": placementModel(10 * placementGiB)}, 10*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	now = now.Add(10 * time.Second)

	f.setState("m", process.StateStopped)
	s.OnSwapDone(SwapDone{ModelID: "m", Generation: f.starts[0].generation, Err: errors.New("load failed")})

	if len(timeoutGrants(f)) != 1 || len(f.grants) != 1 {
		t.Errorf("want exactly one timeout, got %+v", f.grants)
	}
	if s.reserved["m"] != 0 || s.inFlight["m"] != 0 {
		t.Errorf("reserved=%d inFlight=%d after rollback, want 0/0", s.reserved["m"], s.inFlight["m"])
	}
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("stopped resident stayed accounted")
	}
}

// A replica waiter expires independently: the replica load keeps its committed
// reservation and the primary's already-served slot is untouched.
func TestFIFO_PlacementQueueDeadline_Replica(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	s, clock := newReplicaFIFO(t, f,
		map[string]PlacementModel{"m": replicaModel(10*placementGiB, 2)}, nil, 1)
	s.placement.cfg.QueueTimeout = 10 * time.Second

	a := reqCh("m")
	s.OnRequest(a)
	completeReplicaLoad(t, s, f, "m")

	replica := ReplicaKey("m")
	b := reqCh("m")
	s.OnRequest(b)
	if len(f.starts) != 2 || f.starts[1].model != replica {
		t.Fatalf("replica load not started: %+v", f.starts)
	}
	if s.reserved["m"] != 2 {
		t.Fatalf("reserved[m] = %d, want 2 before timeout", s.reserved["m"])
	}

	*clock = clock.Add(10 * time.Second)
	s.OnPlacementTimer()
	if s.reserved["m"] != 1 {
		t.Errorf("reserved[m] = %d, want the served request's slot only", s.reserved["m"])
	}
	if resident := s.placement.residents[replica]; resident == nil || !resident.committed {
		t.Errorf("replica reservation freed by timeout: %+v", resident)
	}

	f.setState(replica, process.StateReady)
	s.OnSwapDone(f.done(replica, nil))
	if f.served(replica) != 0 {
		t.Errorf("expired replica waiter was served")
	}
	if f.served("m") != 1 {
		t.Errorf("primary's served request was disturbed")
	}
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	if s.reserved["m"] != 0 {
		t.Errorf("reserved[m] = %d after the served request finished, want 0", s.reserved["m"])
	}
}

// An idle resident is unloaded at its TTL, its memory is forgotten only after
// the process is confirmed stopped, and the next request loads it again.
func TestFIFO_PlacementTTL_UnloadsIdleResident(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, 10*time.Minute)})
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("m"))
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	completion := now.Add(time.Minute)
	now = completion
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})

	if delay, ok := s.NextPlacementDelay(); !ok || delay != 10*time.Minute {
		t.Fatalf("next delay = %v/%v, want the TTL", delay, ok)
	}

	now = completion.Add(9 * time.Minute)
	s.OnPlacementTimer()
	if len(f.stops) != 0 {
		t.Fatalf("unloaded before the TTL: %+v", f.stops)
	}

	now = completion.Add(10 * time.Minute)
	f.setState("m", process.StateStopped)
	s.OnPlacementTimer()
	if len(f.stops) != 1 || len(f.stops[0].ids) != 1 || f.stops[0].ids[0] != "m" {
		t.Fatalf("want one stop of m, got %+v", f.stops)
	}
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("resident still accounted after a confirmed stop")
	}
	if _, ok := s.placement.logicalByPhysical["m"]; ok {
		t.Errorf("physical mapping retained after a confirmed stop")
	}
	if _, ok := s.NextPlacementDelay(); ok {
		t.Errorf("TTL still scheduled after unload")
	}

	s.OnRequest(reqCh("m"))
	if len(f.starts) != 2 {
		t.Errorf("model was reused instead of reloaded after TTL: %d starts", len(f.starts))
	}
}

func TestFIFO_PlacementTTL_RequestArrivalRace(t *testing.T) {
	t.Run("request wins deadline and remains active", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})

		now = now.Add(time.Minute)
		request := reqCh("m")
		s.OnRequest(request)
		if s.inFlight["m"] != 1 {
			t.Fatalf("arrival at TTL was not admitted to the resident: inFlight=%d", s.inFlight["m"])
		}
		s.OnPlacementTimer()
		if len(f.stops) != 0 {
			t.Fatalf("TTL stopped the process serving the new request: %+v", f.stops)
		}
		if _, ok := s.placement.residents["m"]; !ok {
			t.Fatal("active resident was forgotten by the TTL pass")
		}
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})
		if len(f.stops) != 0 || s.inFlight["m"] != 0 {
			t.Fatalf("completion left an active TTL stop or inference: stops=%+v inFlight=%d", f.stops, s.inFlight["m"])
		}
	})

	t.Run("TTL stop wins and arrival reloads", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})

		now = now.Add(time.Minute)
		f.stopConfirms = true
		s.OnPlacementTimer()
		if _, ok := s.placement.residents["m"]; ok || len(f.stops) != 1 {
			t.Fatalf("confirmed TTL stop was not reconciled: residents=%v stops=%+v", s.placement.residents, f.stops)
		}
		s.OnRequest(reqCh("m"))
		if len(f.starts) != 2 || f.starts[1].model != "m" {
			t.Fatalf("arrival after TTL did not start a fresh load: %+v", f.starts)
		}
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))
		if f.served("m") != 2 || len(s.active) != 0 {
			t.Fatalf("arrival hung or was lost after TTL: served=%d active=%v", f.served("m"), s.active)
		}
	})
}

// TTL is per instance: a replica keeps its own last-completion time, so the
// older primary is unloaded first and the replica only at its own deadline.
func TestFIFO_PlacementTTL_PerReplica(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(fifoReplicaGPUs(now, 2))
	model := ttlModel(10*placementGiB, 10*time.Minute)
	model.MaxReplicas = 2
	model.ReplicaTTL = 10 * time.Minute
	s, clock := newReplicaFIFO(t, f, map[string]PlacementModel{"m": model}, nil, 1)
	replica := ReplicaKey("m")

	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, "m")
	s.OnRequest(reqCh("m"))
	completeReplicaLoad(t, s, f, replica)

	primaryDone := clock.Add(time.Minute)
	replicaDone := primaryDone.Add(2 * time.Minute)
	*clock = primaryDone
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})
	*clock = replicaDone
	s.OnServeDone(ServeDoneEvent{ModelID: replica})

	*clock = primaryDone.Add(10 * time.Minute)
	f.setState("m", process.StateStopped)
	s.OnPlacementTimer()
	if len(f.stops) != 1 || f.stops[0].ids[0] != "m" {
		t.Fatalf("want the primary stopped first, got %+v", f.stops)
	}
	if _, ok := s.placement.residents[replica]; !ok {
		t.Fatalf("replica unloaded before its own TTL")
	}
	if delay, ok := s.NextPlacementDelay(); !ok || delay != 2*time.Minute {
		t.Errorf("next delay = %v/%v, want the replica TTL remainder", delay, ok)
	}

	*clock = replicaDone.Add(10 * time.Minute)
	f.setState(replica, process.StateStopped)
	s.OnPlacementTimer()
	if len(f.stops) != 2 || f.stops[1].ids[0] != replica {
		t.Fatalf("want the replica stopped second, got %+v", f.stops)
	}
	if len(s.placement.residents) != 0 {
		t.Errorf("residents remain after both TTLs: %v", s.placement.residents)
	}
}

// TTL never terminates an instance that is active, still loading/committed,
// protected, or about to be reused by a queued request.
func TestFIFO_PlacementTTL_SkipsLiveResidents(t *testing.T) {
	t.Run("active", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))

		now = now.Add(time.Hour)
		s.OnPlacementTimer()
		if len(f.stops) != 0 {
			t.Fatalf("active resident unloaded: %+v", f.stops)
		}
		if _, ok := s.placement.residents["m"]; !ok {
			t.Fatalf("active resident forgotten")
		}
	})

	t.Run("loading", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))

		now = now.Add(time.Hour)
		s.OnPlacementTimer()
		if len(f.stops) != 0 {
			t.Fatalf("committed load unloaded: %+v", f.stops)
		}
	})

	t.Run("protected", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		model := ttlModel(10*placementGiB, time.Minute)
		model.Protected = true
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": model})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})

		now = now.Add(time.Hour)
		s.OnPlacementTimer()
		if len(f.stops) != 0 {
			t.Fatalf("protected resident unloaded: %+v", f.stops)
		}
	})

	t.Run("pending reuse", func(t *testing.T) {
		now := placementNow
		f := newFakePlacementEffects(oneGPU(24))
		cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
		s := newPlacementFIFO(t, cfg, f)
		s.OnRequest(reqCh("m"))
		f.setState("m", process.StateReady)
		s.OnSwapDone(f.done("m", nil))
		s.OnServeDone(ServeDoneEvent{ModelID: "m"})

		f.setState("foreign", process.StateReady)
		queued := reqCh("m")
		s.OnRequest(queued)
		if len(s.queued) != 1 {
			t.Fatalf("request not queued while unaccounted: %v", s.queued)
		}

		now = now.Add(time.Hour)
		s.OnPlacementTimer()
		if len(f.stops) != 0 {
			t.Fatalf("resident with a pending reuse unloaded: %+v", f.stops)
		}

		delete(f.states, "foreign")
		s.drainQueuePlacement()
		served := false
		for _, grant := range f.grants {
			if grant.err == nil && grant.serve && grant.req.Respond == queued.Respond {
				served = true
			}
		}
		if !served {
			t.Errorf("pending request not served from the resident: %+v", f.grants)
		}
	})
}

// A stop that does not settle keeps the resident accounted and backs the TTL
// off instead of spinning the timer; a later confirmed stop frees it.
func TestFIFO_PlacementTTL_RequiresConfirmedStop(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := placementConfig(f, &now, map[string]PlacementModel{"m": ttlModel(10*placementGiB, time.Minute)})
	s := newPlacementFIFO(t, cfg, f)
	s.OnRequest(reqCh("m"))
	f.setState("m", process.StateReady)
	s.OnSwapDone(f.done("m", nil))
	s.OnServeDone(ServeDoneEvent{ModelID: "m"})

	now = now.Add(time.Minute)
	s.OnPlacementTimer()
	if len(f.stops) != 1 {
		t.Fatalf("want one stop attempt, got %+v", f.stops)
	}
	if _, ok := s.placement.residents["m"]; !ok {
		t.Fatalf("unconfirmed stop forgot the resident's memory")
	}
	if delay, ok := s.NextPlacementDelay(); !ok || delay != time.Minute {
		t.Errorf("next delay = %v/%v, want a retry after the TTL", delay, ok)
	}

	now = now.Add(time.Minute)
	f.setState("m", process.StateShutdown)
	s.OnPlacementTimer()
	if _, ok := s.placement.residents["m"]; ok {
		t.Errorf("confirmed shutdown did not free the resident")
	}
}

// Shutdown clears every deadline and TTL, and later timer calls are harmless.
func TestFIFO_PlacementTimer_Shutdown(t *testing.T) {
	now := placementNow
	f := newFakePlacementEffects(oneGPU(24))
	cfg := lifecycleConfig(f, &now, map[string]PlacementModel{
		"a": ttlModel(20*placementGiB, time.Minute),
		"b": placementModel(20 * placementGiB),
	}, 10*time.Second)
	s := newPlacementFIFO(t, cfg, f)

	s.OnRequest(reqCh("a"))
	s.OnRequest(reqCh("b"))
	if len(s.placement.deadlines) != 2 {
		t.Fatalf("deadlines = %v, want two admitted requests", s.placement.deadlines)
	}

	s.OnShutdown(errors.New("shutting down"))
	if len(s.placement.deadlines) != 0 {
		t.Errorf("deadlines survived shutdown: %v", s.placement.deadlines)
	}
	if _, ok := s.NextPlacementDelay(); ok {
		t.Errorf("timer still armed after shutdown")
	}
	s.OnPlacementTimer()
}

// Legacy FIFO keeps no timer state at all.
func TestFIFO_PlacementTimer_Legacy(t *testing.T) {
	f := newFakeEffects()
	s := newFIFO(&stubPlanner{}, f)

	if _, ok := s.NextPlacementDelay(); ok {
		t.Errorf("legacy FIFO reported a pending timer")
	}
	s.OnPlacementTimer()
	if len(f.starts) != 0 || len(f.grants) != 0 {
		t.Errorf("legacy timer event had side effects: starts=%d grants=%d", len(f.starts), len(f.grants))
	}
}
