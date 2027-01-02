package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// defaultConcurrencyLimit caps simultaneous in-flight requests per model when
// the model config leaves concurrencyLimit unset.
const defaultConcurrencyLimit = 10

// activeSwap tracks one in-flight swap and the callers waiting on it.
type activeSwap struct {
	modelID    string
	generation uint64
	cancel     func() <-chan struct{}
	evict      []string
	waiters    []HandlerReq
}

// FIFO is the default scheduler. Requests are handled in a first-in, first-out order.
// To reduce swapping requests for a model that is already running will be handled
// immediately by the running process.
//
// Requests into this schedule are handled like this:
//
// A B C A B C --> A A B B C C
//
// The strategy is simple and reduces the number of swaps required.
type FIFO struct {
	name    string
	logger  *logmon.Monitor
	planner Swapper
	cfg     config.FifoConfig
	effects Effects

	limits   map[string]int
	costs    map[string]int64
	active   map[string]*activeSwap
	reserved map[string]int
	inFlight map[string]int
	queued   []HandlerReq

	unloading      map[string]bool
	deferred       []HandlerReq
	nextGeneration uint64
}

// NewFIFO builds a FIFO scheduler. Per-model concurrency limits are derived
// from models: each model's ConcurrencyLimit overrides defaultConcurrencyLimit
// when set to a value greater than zero.
func NewFIFO(name string, logger *logmon.Monitor, planner Swapper, cfg config.FifoConfig, models map[string]config.ModelConfig, eff Effects) *FIFO {
	limits := make(map[string]int, len(models))
	costs := make(map[string]int64, len(models))
	for id, mc := range models {
		costs[id] = mc.EvictCost
		limit := defaultConcurrencyLimit
		if mc.ConcurrencyLimit > 0 {
			limit = mc.ConcurrencyLimit
		}
		limits[id] = limit
	}

	return &FIFO{
		name:     name,
		logger:   logger,
		planner:  planner,
		cfg:      cfg,
		effects:  eff,
		limits:   limits,
		costs:    costs,
		active:   make(map[string]*activeSwap),
		reserved: make(map[string]int),
		inFlight: make(map[string]int),
	}
}

// planningRequests includes callers waiting for a model to start. The
// planner should prefer evicting an idle alternative just as it does once
// those requests are serving. Keep inFlight paired with actual grants.
func (s *FIFO) planningRequests() map[string]int {
	if len(s.active) == 0 {
		return s.inFlight
	}
	busy := maps.Clone(s.inFlight)
	for id, sw := range s.active {
		for _, req := range sw.waiters {
			// A client can disconnect before OnCancel reaches the run loop.
			// Leave reservation cleanup to the scheduler.
			select {
			case <-reqDone(req):
			default:
				busy[id]++
			}
		}
	}
	return busy
}

// OnRequest decides what to do with one incoming ServeHTTP request. It never
// blocks indefinitely: any work that has to wait (starting a process, stopping
// siblings, waiting for ready) is deferred to a swap goroutine and reported back
// via OnSwapDone.
//
// The decision tree, in order:
//
//  1. Unknown model — respond with ErrModelNotFound and move on.
//  2. A swap to the same model is already in flight — attach this waiter so
//     one swap serves all callers that asked for the same model.
//  3. Fast path — the target process is already ready, the planner sees
//     nothing to evict, and no in-flight swap is evicting it. Hand back its
//     ServeHTTP immediately.
//  4. Would collide with an in-flight swap (we'd stop their target, or they're
//     stopping us) — park in the queue for OnSwapDone to drain.
//  5. Would evict a process that is still handling requests — park in the
//     queue. OnServeDone will retry when the busy process drains.
//  6. Otherwise — start a new swap. This may run in parallel with other active
//     swaps when their evict sets don't intersect.
func (s *FIFO) OnRequest(req HandlerReq) {
	// (1) Unknown model.
	state, ok := s.effects.ModelState(req.Model)
	if !ok {
		s.logger.Debugf("%s: model %s not handled by this router", s.name, req.Model)
		s.rejectAdmission(req, ErrModelNotFound)
		return
	}

	// Keep the original admission order for requests that must wait for
	// the unload. A later timeout group may still look ready.
	if s.unloading != nil && (s.unloading[req.Model] || state != process.StateReady) {
		s.deferred = append(s.deferred, req)
		return
	}

	if !s.admit(req) {
		return
	}

	// (2) Join an in-flight swap for the same model.
	if sw, ok := s.active[req.Model]; ok {
		s.logger.Debugf("%s: joining in-flight swap for model %s (%d waiters)", s.name, req.Model, len(sw.waiters)+1)
		sw.waiters = append(sw.waiters, req)
		return
	}

	running := s.runningSet(req.Model)
	busy := s.planningRequests()
	evict := s.planner.EvictionFor(req.Model, running, busy)

	// (3) Fast path: ready, nothing to evict, and nobody is evicting us.
	if state == process.StateReady && len(evict) == 0 && !collidesWith(req.Model, evict, s.active) {
		s.logger.Debugf("%s: fast-path serving model %s (already ready)", s.name, req.Model)
		s.grantHandler(req, req.Model)
		return
	}

	// Do not start swaps against a partially unloaded set of models.
	if s.unloading != nil {
		s.enqueue(req)
		return
	}

	// (4) Collision with an in-flight swap — queue.
	if s.waitForSwap(req.Model, running, evict, busy) {
		s.logger.Debugf("%s: queuing request for model %s (collides with in-flight swap)", s.name, req.Model)
		s.enqueue(req)
		return
	}

	// (5) Would evict a busy process — queue until it drains.
	if conflictsWithInFlight(evict, s.inFlight) {
		s.logger.Debugf("%s: queuing request for model %s (would evict in-flight process)", s.name, req.Model)
		s.enqueue(req)
		return
	}

	// (6) Start a new (possibly parallel) swap.
	s.logger.Debugf("%s: starting swap for model %s, evicting %v", s.name, req.Model, evict)
	s.startSwap(req, evict, running, busy)
}

// OnCancel removes a request whose client has disconnected from the queue and
// from every in-flight swap's waiters. If the request was the sole waiter of an
// active swap, the swap goroutine is left to complete on its own — OnSwapDone
// will find no waiters and simply clean up. This prevents drainQueue from ever
// starting a model load for a caller that is no longer there.
func (s *FIFO) OnCancel(req HandlerReq) {
	for i, pending := range s.deferred {
		if pending.Respond == req.Respond {
			copy(s.deferred[i:], s.deferred[i+1:])
			s.deferred[len(s.deferred)-1] = HandlerReq{}
			s.deferred = s.deferred[:len(s.deferred)-1]
			return // not admitted, no reservation to release
		}
	}

	removed := false

	// Prune from the queue.
	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, q := range s.queued {
			if q.Respond == req.Respond {
				removed = true
				s.release(q.Model)
				continue
			}
			kept = append(kept, q)
		}
		s.queued = kept
	}

	// Prune from any active swap's waiters.
	for _, sw := range s.active {
		filtered := sw.waiters[:0]
		for _, w := range sw.waiters {
			if w.Respond == req.Respond {
				removed = true
				s.release(w.Model)
				continue
			}
			filtered = append(filtered, w)
		}
		sw.waiters = filtered
	}

	if removed {
		s.logger.Debugf("%s: cancelled request for model %s pruned from scheduler", s.name, req.Model)
		broadcastQueuePositions(s.queued)
	}
}

// OnEvictionDone keeps the incoming models reserved while reconsidering
// queued requests against the processes that are still running.
func (s *FIFO) OnEvictionDone() {
	s.drainQueue()
}

// OnSwapDone fans the result out to every waiter that joined this swap, removes
// the swap from the active map, then walks the queue once, promoting any items
// that no longer collide with the remaining active set. FIFO order is preserved:
// items still blocked stay in place.
func (s *FIFO) OnSwapDone(ev SwapDone) {
	sw, ok := s.active[ev.ModelID]
	if !ok || sw.generation != ev.Generation {
		return
	}
	<-sw.cancel()
	delete(s.active, ev.ModelID)

	for _, w := range sw.waiters {
		if ev.Err != nil {
			s.grantError(w, ev.Err)
		} else {
			s.grantHandler(w, ev.ModelID)
		}
	}

	s.drainQueue()
}

// OnServeDone decrements the per-model in-flight count and, when that drops to
// zero, retries the queue: requests whose swap was deferred because they would
// have evicted this (now-idle) process can now proceed.
func (s *FIFO) OnServeDone(ev ServeDoneEvent) {
	s.inFlight[ev.ModelID]--
	s.release(ev.ModelID)
	if s.inFlight[ev.ModelID] <= 0 {
		delete(s.inFlight, ev.ModelID)
		s.drainQueue()
	}
}

// OnUnload releases existing waiters for the targets and starts stopping
// the processes. Only unrelated requests that need no swap can proceed.
func (s *FIFO) OnUnload(targets []string, timeout time.Duration) <-chan struct{} {
	unloadErr := fmt.Errorf("%s: model unloaded", s.name)

	targetSet := make(map[string]bool, len(targets))
	for _, id := range targets {
		targetSet[id] = true
	}

	// Signal every swap now. The unload worker waits for them to exit
	// before stopping the targets, so none can restart after unloading.
	var swaps []<-chan struct{}
	var evicting []string
	for id := range targetSet {
		sw, ok := s.active[id]
		if !ok {
			continue
		}
		swaps = append(swaps, sw.cancel())
		evicting = append(evicting, sw.evict...)
		for _, w := range sw.waiters {
			s.grantError(w, unloadErr)
		}
		delete(s.active, id)
	}

	// Drop queued requests addressed to unloaded models. Requests for other
	// models stay queued and may benefit from drainQueue at the end.
	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, w := range s.queued {
			if targetSet[w.Model] {
				s.grantError(w, unloadErr)
				continue
			}
			kept = append(kept, w)
		}
		s.queued = kept
	}

	// Evictions can still be in progress even though their swaps no
	// longer appear in active. Keep existing waiters for those models.
	for _, id := range evicting {
		targetSet[id] = true
	}
	s.unloading = targetSet
	return s.effects.StartUnload(timeout, targets, swaps)
}

// OnUnloadDone plans queued requests against the remaining models.
func (s *FIFO) OnUnloadDone() {
	s.unloading = nil
	s.drainQueue()
	for _, req := range s.deferred {
		s.OnRequest(req)
	}
	s.deferred = nil
}

// afterSwaps leaves the live set intact for conflict checks and swap starts.
func (s *FIFO) afterSwaps(running []string) ([]string, map[string]bool) {
	if len(s.active) == 0 {
		return running, nil
	}
	evicting := make(map[string]bool)
	for _, sw := range s.active {
		for _, id := range sw.evict {
			evicting[id] = true
		}
	}
	remaining := make([]string, 0, len(running))
	for _, id := range running {
		if !evicting[id] {
			remaining = append(remaining, id)
		}
	}
	return remaining, evicting
}

// If a pending stop changes which residents must be evicted, replan
// when it finishes. An unchanged plan can proceed in parallel.
func (s *FIFO) waitForSwap(target string, running, evict []string, busy map[string]int) bool {
	if collidesWith(target, evict, s.active) {
		return true
	}
	if len(evict) == 0 || len(s.active) == 0 {
		return false
	}
	remaining, _ := s.afterSwaps(running)
	return len(remaining) < len(running) && !slices.Equal(evict, s.planner.EvictionFor(target, remaining, busy))
}

// Evictions reports the additional stops each target would require after
// committed swaps. OnRequest still checks the live set before starting one.
func (s *FIFO) Evictions(targets []string) map[string]Eviction {
	busy := s.planningRequests()
	remaining, evicting := s.afterSwaps(s.runningSet(""))
	out := make(map[string]Eviction, len(targets))
	for _, target := range targets {
		state, ok := s.effects.ModelState(target)
		if !ok {
			continue
		}
		if s.unloading != nil && (s.unloading[target] || collidesWith(target, nil, s.active)) && state == process.StateReady {
			state = process.StateStopping
		}
		// A request for a target with a swap in flight joins that swap
		// (OnRequest step 2), so it stops nothing beyond what is committed.
		if _, swapping := s.active[target]; swapping {
			if state != process.StateReady {
				state = process.StateStarting
			}
			out[target] = Eviction{State: state}
			continue
		}
		if evicting[target] && state == process.StateReady {
			state = process.StateStopping
		}
		evict := s.planner.EvictionFor(target, remaining, busy)
		var cost int64
		for _, id := range evict {
			cost += s.costs[id]
		}
		out[target] = Eviction{Models: evict, Cost: cost, State: state}
	}
	return out
}

// OnShutdown grants err to every waiter still held by the scheduler.
func (s *FIFO) OnShutdown(err error) {
	for _, req := range s.deferred {
		s.rejectAdmission(req, err)
	}
	s.deferred = nil
	for _, sw := range s.active {
		<-sw.cancel()
		for _, w := range sw.waiters {
			s.grantError(w, err)
		}
	}
	for _, w := range s.queued {
		s.grantError(w, err)
	}
}

// grantHandler hands the caller a tracked handler for modelID and, only if the
// caller was still there to receive it, bumps the in-flight count. Incrementing
// when the grant failed would strand the counter and block future evictions.
// Concurrency-limit rejection happens earlier in admit, before a request can
// start the loading stream.
func (s *FIFO) grantHandler(req HandlerReq, modelID string) {
	if err := swaputil.SetReqData(req.Ctx, "fifo_priority", strconv.Itoa(s.cfg.Priority[req.Model])); err != nil {
		s.logger.Debugf("failed to set fifo_priority metadata: %v", err)
	}

	if s.effects.GrantServe(req, modelID) {
		s.inFlight[modelID]++
	} else {
		s.release(modelID)
	}
}

// grantError reports a post-admission error to the caller and releases the
// request's reserved concurrency slot.
func (s *FIFO) grantError(req HandlerReq, err error) {
	s.release(req.Model)
	s.effects.GrantError(req, err)
}

// admit performs the pre-stream admission handshake. Accepted requests reserve
// one future serving slot until they serve, cancel while waiting, or receive a
// post-admission error.
func (s *FIFO) admit(req HandlerReq) bool {
	limit := s.limit(req.Model)
	if s.reserved[req.Model] >= limit && len(s.queued) > 0 {
		// A retry can arrive before OnCancel frees its place in the queue.
		before := len(s.queued)
		s.queued = slices.DeleteFunc(s.queued, s.releaseCancelled)
		if len(s.queued) != before {
			broadcastQueuePositions(s.queued)
		}
	}
	if s.reserved[req.Model] >= limit {
		s.rejectAdmission(req, swaputil.ConcurrencyLimitError{})
		return false
	}
	if !sendAdmission(req, nil) {
		return false
	}
	s.reserved[req.Model]++
	return true
}

func (s *FIFO) rejectAdmission(req HandlerReq, err error) {
	sendAdmission(req, err)
}

func sendAdmission(req HandlerReq, err error) bool {
	if req.Admit == nil {
		return true
	}
	done := reqDone(req)
	select {
	case <-done:
		return false
	default:
	}
	select {
	case req.Admit <- err:
		return true
	case <-done:
		return false
	}
}

func reqDone(req HandlerReq) <-chan struct{} {
	if req.Ctx == nil {
		return nil
	}
	return req.Ctx.Done()
}

// releaseCancelled returns true when the request must be removed from the
// queue. A late OnCancel then has no reservation left to release.
func (s *FIFO) releaseCancelled(req HandlerReq) bool {
	select {
	case <-reqDone(req):
		s.release(req.Model)
		return true
	default:
		return false
	}
}

func (s *FIFO) release(modelID string) {
	if s.reserved[modelID] <= 0 {
		panic(fmt.Sprintf("%s: release without reservation for model %s", s.name, modelID))
	}
	s.reserved[modelID]--
	if s.reserved[modelID] == 0 {
		delete(s.reserved, modelID)
	}
}

// limit returns the per-model concurrency cap, defaulting to
// defaultConcurrencyLimit when the model has no explicit entry.
func (s *FIFO) limit(modelID string) int {
	if l, ok := s.limits[modelID]; ok {
		return l
	}
	return defaultConcurrencyLimit
}

// startSwap records the swap as active and launches it via Effects. It passes
// the same running set and in-flight counts to the planner for logging.
func (s *FIFO) startSwap(initial HandlerReq, evict, running []string, busy map[string]int) {
	// The caller may have disconnected while the planner chose victims.
	if s.releaseCancelled(initial) {
		return
	}
	s.nextGeneration++
	sw := &activeSwap{
		modelID:    initial.Model,
		generation: s.nextGeneration,
		evict:      evict,
		waiters:    []HandlerReq{initial},
	}
	s.active[initial.Model] = sw
	s.planner.OnSwapStart(initial.Model, running, busy)
	sw.cancel = s.effects.StartSwap(initial.Model, sw.generation, evict)
}

// enqueue inserts req into the queue in priority order: it goes just before the
// first queued item whose priority is strictly lower, so higher-priority models
// are serviced first while equal-priority requests keep their arrival (FIFO)
// order. Priorities come from the FifoConfig; unlisted models default to 0.
func (s *FIFO) enqueue(req HandlerReq) {
	p := s.cfg.Priority[req.Model]
	i := len(s.queued)
	for j, q := range s.queued {
		if s.cfg.Priority[q.Model] < p {
			i = j
			break
		}
	}
	s.queued = append(s.queued, HandlerReq{})
	copy(s.queued[i+1:], s.queued[i:])
	s.queued[i] = req
	broadcastQueuePositions(s.queued)
}

// drainQueue walks the queued requests in order, re-running the OnRequest
// decision tree against the (now smaller) active set. Items that can now start
// or join become satisfied; items still blocked remain queued in original order
// so they get another chance on the next swap completion.
func (s *FIFO) drainQueue() {
	if s.unloading != nil || len(s.queued) == 0 {
		return
	}
	pending := s.queued
	var remaining []HandlerReq
	for _, req := range pending {
		if s.releaseCancelled(req) {
			continue
		}
		state, ok := s.effects.ModelState(req.Model)
		if !ok {
			s.grantError(req, ErrModelNotFound)
			continue
		}
		if sw, ok := s.active[req.Model]; ok {
			s.logger.Debugf("%s: queued request for model %s now joining in-flight swap", s.name, req.Model)
			sw.waiters = append(sw.waiters, req)
			continue
		}
		running := s.runningSet(req.Model)
		busy := s.planningRequests()
		evict := s.planner.EvictionFor(req.Model, running, busy)
		if state == process.StateReady && len(evict) == 0 && !collidesWith(req.Model, evict, s.active) {
			s.logger.Debugf("%s: queued request for model %s now served fast-path", s.name, req.Model)
			s.grantHandler(req, req.Model)
			continue
		}
		if s.waitForSwap(req.Model, running, evict, busy) {
			remaining = append(remaining, req)
			continue
		}
		if conflictsWithInFlight(evict, s.inFlight) {
			remaining = append(remaining, req)
			continue
		}
		s.logger.Debugf("%s: queued request for model %s now starting swap, evicting %v", s.name, req.Model, evict)
		s.startSwap(req, evict, running, busy)
	}
	s.queued = remaining
	broadcastQueuePositions(s.queued)
}

// runningSet returns the models to account for when planning target. The
// result is sorted so eviction decisions derived from it are deterministic.
func (s *FIFO) runningSet(target string) []string {
	live := make(map[string]struct{})
	for id := range s.effects.RunningModels() {
		live[id] = struct{}{}
	}
	// Counting both sides of a swap can put an unrelated pool over
	// budget. Keep outgoing models until they stop if target needs
	// any of their pools. Always reserve space for incoming models.
	if pools, ok := s.planner.(poolPlanner); ok && target != "" {
		for _, sw := range s.active {
			for _, id := range sw.evict {
				if !pools.SharesPool(target, id) {
					delete(live, id)
				}
			}
		}
	}
	for _, id := range activeTargets(s.active, target) {
		live[id] = struct{}{}
	}
	var out []string
	for id := range live {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// activeTargets returns the IDs of every in-flight swap target except exclude.
// The planner uses this to account for models committed to but not yet reflected
// in process state.
func activeTargets(active map[string]*activeSwap, exclude string) []string {
	if len(active) == 0 {
		return nil
	}
	out := make([]string, 0, len(active))
	for id := range active {
		if id == exclude {
			continue
		}
		out = append(out, id)
	}
	return out
}

// collidesWith reports whether a new swap with this target and evict set can
// safely run alongside the currently active swaps. Same-target callers should
// JOIN (handled before this) — they do not collide with themselves.
func collidesWith(target string, evict []string, active map[string]*activeSwap) bool {
	for id, sw := range active {
		if id == target {
			continue
		}
		if containsString(evict, id) {
			return true
		}
		if containsString(sw.evict, target) {
			return true
		}
		if slicesOverlap(evict, sw.evict) {
			return true
		}
	}
	return false
}

// slicesOverlap reports whether xs and ys share any common element.
func slicesOverlap(xs, ys []string) bool {
	for _, x := range xs {
		if containsString(ys, x) {
			return true
		}
	}
	return false
}

// conflictsWithInFlight reports whether any model in evict is still handling
// requests. Stopping a busy process would cancel its callers' connections, so
// the scheduler defers the swap until those callers finish.
func conflictsWithInFlight(evict []string, inFlight map[string]int) bool {
	for _, m := range evict {
		if inFlight[m] > 0 {
			return true
		}
	}
	return false
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// broadcastQueuePositions sends each queued request its current 1-indexed
// position. Sends are non-blocking: if the channel is full, the old value is
// drained first so the consumer always sees the latest position.
func broadcastQueuePositions(queued []HandlerReq) {
	for i, req := range queued {
		pos := i + 1
		select {
		case req.PositionCh <- pos:
		default:
			select {
			case <-req.PositionCh:
			default:
			}
			select {
			case req.PositionCh <- pos:
			default:
			}
		}
	}
}
