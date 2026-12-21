package router

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

type shutdownReq struct {
	timeout time.Duration
	respond chan error
}

type unloadReq struct {
	targets []string
	timeout time.Duration
	respond chan struct{}
}

type gpuStartCircuit struct {
	failures int
	until    time.Time
}

// baseRouter owns the channels, run-loop, and process machinery shared by every
// concrete router. Concrete routers embed *baseRouter and supply a
// scheduler.Swapper describing how eviction sets are decided. baseRouter
// implements scheduler.Effects so the scheduler can call back for side-effects.
type baseRouter struct {
	name      string
	config    config.Config
	processes map[string]process.Process
	logger    *logmon.Monitor
	schedule  scheduler.Scheduler

	// shutdownCtx governs the request machinery: cancelling it tells grant()
	// and ServeHTTP to stop granting and reject callers. It is deliberately
	// separate from procCtx — see procCtx below.
	shutdownCtx  context.Context
	shutdownFn   context.CancelFunc
	shuttingDown atomic.Bool

	// procCtx is the parent context for every managed process and governs
	// process lifetime only. handleShutdown stops processes gracefully via
	// Stop() and cancels procCtx afterwards, so teardown is never a context
	// cancel racing the graceful path (which collapsed the grace to 100ms and
	// let the caller return before children were reaped — see process run loop).
	procCtx    context.Context
	procCancel context.CancelFunc

	handlerCh   chan scheduler.HandlerReq
	cancelCh    chan scheduler.HandlerReq
	shutdownCh  chan shutdownReq
	unloadCh    chan unloadReq
	evictionsCh chan evictionsReq
	controlCh   chan func()
	swapDoneCh  chan scheduler.SwapDone
	serveDoneCh chan scheduler.ServeDoneEvent

	runDone         chan struct{}
	requestSequence atomic.Uint64

	// startGate, when set, is called before every swap. A non-nil error
	// refuses the swap: nothing is stopped or started and the swap's waiters
	// get the error. See SetStartGate.
	startGate atomic.Pointer[func() error]

	// placementGPUs is the immutable GPU snapshot, in configured UUID order,
	// that StartPlacement uses to turn a decision vector into per-GPU byte
	// budgets. NewCapacity sets it once before the run loop starts.
	placementGPUs    []scheduler.GPU
	gpuMonitor       atomic.Pointer[gpuInventoryMonitor]
	placementMu      sync.Mutex
	placementMemory  map[string]map[string]int64
	gpuStartCircuits map[string]map[string]gpuStartCircuit

	// logicalByProcess maps private replica process keys back to their
	// canonical model ID. It is written once before the run loop starts and
	// only read afterwards, so no lock is needed.
	logicalByProcess map[string]string

	// testProcessed, when non-nil, receives one event after each handlerReq
	// or swapDone has been fully processed by run(). Tests use it to wait
	// for run() to reach a deterministic state without sleeping. serveDone
	// events are intentionally NOT signalled here so test event counts
	// remain stable.
	testProcessed chan struct{}
}

func newBaseRouter(
	name string,
	conf config.Config,
	processes map[string]process.Process,
	logger *logmon.Monitor,
	planner scheduler.Swapper,
) (*baseRouter, error) {
	shutdownCtx, shutdownFn := context.WithCancel(context.Background())
	procCtx, procCancel := context.WithCancel(context.Background())
	b := &baseRouter{
		name:             name,
		config:           conf,
		processes:        processes,
		logger:           logger,
		shutdownCtx:      shutdownCtx,
		shutdownFn:       shutdownFn,
		procCtx:          procCtx,
		procCancel:       procCancel,
		handlerCh:        make(chan scheduler.HandlerReq),
		cancelCh:         make(chan scheduler.HandlerReq),
		shutdownCh:       make(chan shutdownReq),
		unloadCh:         make(chan unloadReq),
		evictionsCh:      make(chan evictionsReq),
		controlCh:        make(chan func()),
		swapDoneCh:       make(chan scheduler.SwapDone),
		serveDoneCh:      make(chan scheduler.ServeDoneEvent),
		runDone:          make(chan struct{}),
		gpuStartCircuits: make(map[string]map[string]gpuStartCircuit),
	}
	sched, err := scheduler.New(conf, name, logger, planner, b)
	if err != nil {
		return nil, err
	}
	b.schedule = sched
	return b, nil
}

func (b *baseRouter) notifyProcessed() {
	if b.testProcessed != nil {
		b.testProcessed <- struct{}{}
	}
}

func (b *baseRouter) run() {
	defer close(b.runDone)

	// Placement mode needs exactly one stoppable timer. It is armed only when
	// the scheduler reports a pending queue deadline or TTL, so legacy routers
	// never allocate one. Every event recomputes the delay from fresh state.
	timerScheduler, timerEnabled := b.schedule.(scheduler.PlacementTimer)
	var placementTimer *time.Timer
	var placementTimerCh <-chan time.Time
	stopPlacementTimer := func() {
		if placementTimer == nil {
			return
		}
		if !placementTimer.Stop() {
			select {
			case <-placementTimer.C:
			default:
			}
		}
		placementTimerCh = nil
	}
	defer stopPlacementTimer()
	resetPlacementTimer := func() {
		stopPlacementTimer()
		if !timerEnabled {
			return
		}
		delay, ok := timerScheduler.NextPlacementDelay()
		if !ok {
			return
		}
		if delay < 0 {
			delay = 0
		}
		if placementTimer == nil {
			placementTimer = time.NewTimer(delay)
		} else {
			placementTimer.Reset(delay)
		}
		placementTimerCh = placementTimer.C
	}
	resetPlacementTimer()

	for {
		select {
		case req := <-b.shutdownCh:
			b.handleShutdown(req)
			return

		case req := <-b.handlerCh:
			b.schedule.OnRequest(req)
			b.notifyProcessed()

		case req := <-b.cancelCh:
			b.schedule.OnCancel(req)
			b.notifyProcessed()

		case req := <-b.unloadCh:
			b.schedule.OnUnload(req.targets, req.timeout)
			close(req.respond)
			b.notifyProcessed()

		case req := <-b.evictionsCh:
			req.respond <- b.schedule.Evictions(req.targets)

		case control := <-b.controlCh:
			control()

		case ev := <-b.swapDoneCh:
			b.schedule.OnSwapDone(ev)
			b.notifyProcessed()

		case ev := <-b.serveDoneCh:
			b.schedule.OnServeDone(ev)

		case <-placementTimerCh:
			placementTimerCh = nil
			timerScheduler.OnPlacementTimer()
		}
		resetPlacementTimer()
	}
}

// grant sends a response back to the caller of ServeHTTP and tells us
// whether the caller was still there to receive it.
//
// Each ServeHTTP creates a fresh, UNBUFFERED respond channel and parks in
// a select waiting on it. "Unbuffered" is the important word: a send only
// completes when the other side is actively receiving. So if this send
// succeeds, we know for a fact the caller picked up the response and will
// act on it. If the caller has already given up (its request context was
// cancelled, e.g. the HTTP client disconnected) or the router is shutting
// down, the send never lands, one of the other select cases fires, and we
// report back that the grant did NOT happen.
//
// That distinction matters for in-flight bookkeeping — see GrantServe.
func (b *baseRouter) grant(req scheduler.HandlerReq, resp scheduler.HandlerResp) bool {
	select {
	case req.Respond <- resp:
		return true
	case <-req.Ctx.Done():
		return false
	case <-b.shutdownCtx.Done():
		return false
	}
}

// ModelState implements scheduler.Effects.
func (b *baseRouter) ModelState(modelID string) (process.ProcessState, bool) {
	p, ok := b.processes[modelID]
	if !ok {
		var zero process.ProcessState
		return zero, false
	}
	return p.State(), true
}

// SetStartGate installs a check that runs before every swap; a nil gate
// removes it. Swaps are the only way the router starts a process, so a gate
// that returns an error keeps every model stopped. A swap whose gate check
// passed before the gate started refusing is cancelled by the next Unload,
// which joins active swaps before stopping processes.
func (b *baseRouter) SetStartGate(gate func() error) {
	if gate == nil {
		b.startGate.Store(nil)
		return
	}
	b.startGate.Store(&gate)
}

// StartSwap implements scheduler.Effects, launching the swap goroutine.
func (b *baseRouter) StartSwap(modelID string, generation uint64, evict []string) func() {
	ctx, cancel := context.WithCancel(b.shutdownCtx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if gate := b.startGate.Load(); gate != nil {
			if err := (*gate)(); err != nil {
				b.reportSwapDone(ctx, modelID, generation, err)
				return
			}
		}
		b.doSwap(ctx, modelID, generation, evict)
	}()
	return func() {
		cancel()
		<-done
	}
}

// GrantError implements scheduler.Effects.
func (b *baseRouter) GrantError(req scheduler.HandlerReq, err error) {
	b.grant(req, scheduler.HandlerResp{Err: err})
}

// GrantServe implements scheduler.Effects. It hands the caller a wrapped
// p.ServeHTTP (via trackedServe) so the run loop hears about the request
// finishing, and reports whether the caller received it. The scheduler bumps
// its in-flight count only on a true return: if grant() returns false the
// caller already walked away and trackedServe will never run, so no matching
// decrement will ever arrive — incrementing would strand the counter at >0 and
// the router would never again be willing to evict this model.
func (b *baseRouter) GrantServe(req scheduler.HandlerReq, modelID string) bool {
	p := b.processes[modelID]
	return b.grant(req, scheduler.HandlerResp{HandleFunc: b.trackedServe(modelID, req.RequestID, req.Inference, p)})
}

// StopProcesses implements scheduler.Effects, stopping the named processes in
// parallel and blocking until all have stopped.
func (b *baseRouter) StopProcesses(timeout time.Duration, ids []string) {
	var wg sync.WaitGroup
	for _, id := range ids {
		p, ok := b.processes[id]
		if !ok {
			continue
		}
		wg.Add(1)
		go func(id string, p process.Process) {
			defer wg.Done()
			if err := p.Stop(timeout); err != nil {
				b.logger.Warnf("%s: stopping %s failed: %v", b.name, id, err)
			}
		}(id, p)
	}
	wg.Wait()
}

// StopProcessesAsync stops processes without holding the router event loop.
// Completion is delivered as a control event so scheduler state stays
// serialized with requests, timers, and serve-done notifications.
func (b *baseRouter) StopProcessesAsync(timeout time.Duration, ids []string, done func()) {
	go func() {
		b.StopProcesses(timeout, ids)
		select {
		case b.controlCh <- done:
		case <-b.shutdownCtx.Done():
		case <-b.runDone:
		}
	}()
}

// trackedServe is the wrapper that closes the loop on in-flight tracking.
// It runs p.ServeHTTP normally; the only added behaviour is a deferred
// send on serveDoneCh after the handler returns. That send is what tells
// the run loop "this model now has one fewer request in flight — go look
// at the queue again, you may be able to start a swap you previously had
// to defer."
//
// The select on shutdownCtx.Done() is a release valve: if the router is
// already shutting down, nobody is reading serveDoneCh, so we drop the
// notification rather than blocking the HTTP goroutine forever.
func (b *baseRouter) trackedServe(modelID, requestID string, inference bool, p process.Process) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if placementMode(b.config) {
			w.Header().Set("X-Llama-Swap-Instance", modelID)
		}
		setLocalHint(r, p)
		gpus := b.inflightGPUIDs(r.Context(), modelID)
		swaputil.ReportInflightGPUs(r.Context(), gpus)
		if placementMode(b.config) && len(gpus) > 0 {
			labels := make([]string, 0, len(gpus))
			configured := b.config.Routing.Router.Settings.Capacity.Placement.GPUs
			for _, uuid := range gpus {
				label := uuid
				for i, gpu := range configured {
					if gpu.UUID == uuid {
						label = fmt.Sprintf("GPU%d", i)
						break
					}
				}
				labels = append(labels, label)
			}
			w.Header().Set("X-Llama-Swap-GPUs", strings.Join(labels, ","))
		}
		defer func() {
			select {
			case b.serveDoneCh <- scheduler.ServeDoneEvent{ModelID: modelID, RequestID: requestID, Inference: inference}:
			case <-b.shutdownCtx.Done():
			}
		}()
		p.ServeHTTP(w, r)
	}
}

func (b *baseRouter) inflightGPUIDs(ctx context.Context, physicalID string) []string {
	if placementMode(b.config) {
		status, err := b.PlacementStatus(ctx)
		if err != nil {
			return nil
		}
		return placementInstanceGPUs(status.Instances, physicalID)
	}
	modelID := b.logicalModelID(physicalID)
	model, ok := b.config.Models[modelID]
	if !ok {
		model, ok = b.config.Models[physicalID]
	}
	if !ok {
		return nil
	}
	devices := cudaVisibleDevices(model.Env, "", false)
	uuids := devices[:0]
	for _, device := range devices {
		if strings.HasPrefix(strings.ToUpper(device), "GPU-") {
			uuids = append(uuids, device)
		}
	}
	return uuids
}

func cudaVisibleDevices(modelEnv []string, inherited string, inheritedSet bool) []string {
	value, found := "", false
	for _, entry := range modelEnv {
		key, item, ok := strings.Cut(entry, "=")
		if ok && key == "CUDA_VISIBLE_DEVICES" {
			value, found = item, true
		}
	}
	if !found && inheritedSet {
		value, found = inherited, true
	}
	if !found || strings.TrimSpace(value) == "" {
		return nil
	}
	devices := strings.Split(value, ",")
	out := make([]string, 0, len(devices))
	for _, device := range devices {
		if device = strings.TrimSpace(device); device != "" {
			out = append(out, device)
		}
	}
	return out
}

func placementInstanceGPUs(instances []scheduler.ManualInstanceStatus, physicalID string) []string {
	for _, instance := range instances {
		if instance.ID == physicalID {
			return append([]string(nil), instance.GPUs...)
		}
	}
	return nil
}

// setLocalHint tells the metrics middleware, through the request's hint,
// that a local process serves r and which upstream it detected.
func setLocalHint(r *http.Request, p process.Process) {
	if h := hint.From(r.Context()); h != nil {
		h.Route = hint.RouteLocal
		h.PeerID = ""
		h.Upstream = p.Status().Upstream
	}
}

func (b *baseRouter) doSwap(ctx context.Context, modelID string, generation uint64, toStop []string) {
	timeout := b.healthCheckTimeout()

	var wg sync.WaitGroup
	for _, mID := range toStop {
		wg.Add(1)
		go func(p process.Process, id string) {
			defer wg.Done()
			if err := p.Stop(timeout); err != nil {
				b.logger.Warnf("%s: stopping %s failed: %v", b.name, id, err)
			}
		}(b.processes[mID], mID)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}

	// EnsureReady rather than a State() check followed by Run: the router must
	// not assume anything about the process. Deciding out here means acting on
	// a snapshot that the process's own run loop can invalidate at any moment —
	// a TTL unload landing in that window used to leave the swap waiting on a
	// process nobody was ever going to start (issue #946). EnsureReady makes
	// the same decision inside the process, where the state is owned.
	target := b.processes[modelID]
	err := target.EnsureReady(ctx, timeout)
	if err != nil && ctx.Err() == nil {
		// Cancellation during unload or shutdown is expected.
		b.logger.Warnf("%s: starting %s failed: %v", b.name, modelID, err)
	}

	b.reportSwapDone(ctx, modelID, generation, err)
}

// reportSwapDone tells the run loop a swap finished, unless the swap was
// cancelled first.
func (b *baseRouter) reportSwapDone(ctx context.Context, modelID string, generation uint64, err error) {
	select {
	case b.swapDoneCh <- scheduler.SwapDone{ModelID: modelID, Generation: generation, Err: err}:
	case <-ctx.Done():
	}
}

func (b *baseRouter) handleShutdown(req shutdownReq) {
	shutdownErr := fmt.Errorf("%s is shutting down", b.name)

	// Cancel shutdownCtx first so any waiter that is currently parked on
	// its respond channel can exit via its own shutdownCtx.Done() branch.
	// The OnShutdown grants below then either land (waiter happened to receive
	// before noticing shutdown) or fall through immediately via grant's
	// shutdownCtx case — either way the waiter sees a non-OK response.
	// This does NOT touch processes: their lifetime is procCtx, cancelled
	// only after the graceful Stop() calls below have reaped them.
	b.shutdownFn()

	b.schedule.OnShutdown(shutdownErr)

	stopTimeout := req.timeout
	if stopTimeout <= 0 {
		stopTimeout = b.healthCheckTimeout()
	}

	var wg sync.WaitGroup
	for i, p := range b.processes {
		wg.Add(1)
		go func(id string, p process.Process) {
			defer wg.Done()
			if err := p.Stop(stopTimeout); err != nil {
				b.logger.Warnf("%s failed to stop process %s: %v", b.name, id, err)
			}
		}(i, p)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	if req.timeout > 0 {
		select {
		case <-done:
		case <-time.After(req.timeout):
			<-done
		}
	} else {
		<-done
	}

	// Every process is stopped (children reaped via Stop()). Cancel procCtx so
	// the process run-loop goroutines exit; they are already StateStopped, so
	// this is a clean no-op kill rather than a forced teardown.
	b.procCancel()

	req.respond <- nil
}

func (b *baseRouter) healthCheckTimeout() time.Duration {
	t := time.Duration(b.config.HealthCheckTimeout) * time.Second
	if t <= 0 {
		return 30 * time.Second
	}
	return t
}

// unloadTimeout returns the graceful stop timeout for a model. Config parsing
// guarantees both the global and per-model unloadTimeout are populated (a zero
// model value is rewritten to the global default on parse), so no zero handling
// is needed here.
func (b *baseRouter) unloadTimeout(modelID string) time.Duration {
	if mc, ok := b.config.Models[b.logicalModelID(modelID)]; ok {
		return time.Duration(mc.UnloadTimeout) * time.Second
	}
	return time.Duration(b.config.UnloadTimeout) * time.Second
}

// Handles reports whether model has a process on this router. Private replica
// keys are never requestable, even though their processes exist. Legacy routers
// have no replica keys and keep the original processes-map behavior.
func (b *baseRouter) Handles(model string) bool {
	if _, private := b.logicalByProcess[model]; private {
		return false
	}
	_, ok := b.processes[model]
	return ok
}

// logicalModelID maps a private replica process key to its canonical model ID.
// Every other ID, including canonical ones, is returned unchanged.
func (b *baseRouter) logicalModelID(processID string) string {
	if logical, ok := b.logicalByProcess[processID]; ok {
		return logical
	}
	return processID
}

func (b *baseRouter) ProcessLogger(modelID string) (*logmon.Monitor, bool) {
	if p, ok := b.processes[modelID]; ok {
		return p.Logger(), true
	}
	return nil, false
}

// RunningModels returns the current state of every logical model that is not
// stopped or shut down. Replica processes are folded into their canonical ID.
// The processes map keys are fixed at construction and State() is a snapshot,
// so this is safe to call without the run loop.
func (b *baseRouter) RunningModels() map[string]process.ProcessState {
	running := make(map[string]process.ProcessState)
	for id, st := range b.RunningStatus() {
		running[id] = st.State
	}
	return running
}

// RunningModelConfigs returns the config used by each loaded process, even
// when a later reload removed that model from the current configuration.
func (b *baseRouter) RunningModelConfigs() map[string]config.ModelConfig {
	out := make(map[string]config.ModelConfig)
	for id := range b.RunningModels() {
		logical := b.logicalModelID(id)
		if model, ok := b.config.Models[logical]; ok {
			out[logical] = model
		}
	}
	return out
}

// RunningStatus returns one logical status per model that has at least one
// process not stopped or shut down. When several copies run, the most usable
// state wins and the canonical copy wins ties, so callers never see a private
// replica key.
func (b *baseRouter) RunningStatus() map[string]process.Status {
	ids := make([]string, 0, len(b.processes))
	for id := range b.processes {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	running := make(map[string]process.Status)
	for _, id := range ids {
		st := b.processes[id].Status()
		if st.State == process.StateStopped || st.State == process.StateShutdown {
			continue
		}
		logical := b.logicalModelID(id)
		if existing, ok := running[logical]; ok && statusRank(existing.State) <= statusRank(st.State) {
			continue
		}
		running[logical] = st
	}
	return running
}

// statusRank orders process states by how useful they are to a client: a ready
// copy beats one that is still starting, which beats one that is stopping.
func statusRank(state process.ProcessState) int {
	switch state {
	case process.StateReady:
		return 0
	case process.StateStarting:
		return 1
	case process.StateStopping:
		return 2
	default:
		return 3
	}
}

// PlacementRunningModels returns physical process states keyed by the exact
// process IDs the placement scheduler uses: canonical model IDs plus private
// replica keys. It is the reconciliation view for R3; RunningModels and
// RunningStatus stay logical for clients and the rest of the server.
func (b *baseRouter) PlacementRunningModels() map[string]process.ProcessState {
	running := make(map[string]process.ProcessState)
	for id, p := range b.processes {
		state := p.State()
		if state == process.StateStopped || state == process.StateShutdown {
			continue
		}
		running[id] = state
	}
	return running
}

// Unload stops the named models, or every running model when none are named.
// It blocks until each targeted process has stopped.
//
// The request is funneled through the run loop so eviction is coordinated
// with the rest of the router's state: pending swap waiters for an
// unloaded model are released with an error, queued requests for unloaded
// models are dropped, and any deferred swaps that were waiting on those
// models become eligible to start.
//
// In-flight requests being served by an unloaded process are not waited
// for — Stop kills the upstream, those callers see whatever error the
// reverse proxy surfaces and may retry. Their trackedServe defers fire
// normally and decrement inFlight as the dying handlers return.
//
// A timeout <= 0 unloads each targeted model with its configured
// unloadTimeout: targets sharing a timeout are stopped in parallel within one
// unload request, and the requests are processed smallest timeout first. The
// requests are sequential, so a hung stop on a large model (long timeouts
// usually mean multi-node unloads) cannot delay reclaiming the quick ones
// queued behind it. A positive timeout overrides the configured values and
// stops every target with that timeout.
func (b *baseRouter) Unload(timeout time.Duration, models ...string) {
	targets := models
	if len(targets) == 0 {
		targets = make([]string, 0, len(b.processes))
		for id := range b.processes {
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return
	}

	if timeout > 0 {
		b.sendUnload(targets, timeout)
		return
	}
	buckets := make(map[time.Duration][]string)
	for _, id := range targets {
		t := b.unloadTimeout(id)
		buckets[t] = append(buckets[t], id)
	}
	timeouts := make([]time.Duration, 0, len(buckets))
	for t := range buckets {
		timeouts = append(timeouts, t)
	}
	sort.Slice(timeouts, func(i, j int) bool { return timeouts[i] < timeouts[j] })
	for _, t := range timeouts {
		b.sendUnload(buckets[t], t)
	}
}

// sendUnload funnels one unload request through the run loop and blocks until
// the scheduler has stopped the targeted processes.
func (b *baseRouter) sendUnload(targets []string, timeout time.Duration) {
	req := unloadReq{targets: targets, timeout: timeout, respond: make(chan struct{})}
	select {
	case b.unloadCh <- req:
	case <-b.runDone:
		return
	}
	<-req.respond
}

// evictionsReq asks the run loop for an eviction plan. respond is buffered so
// the run loop never blocks on a caller that has gone away.
type evictionsReq struct {
	targets []string
	respond chan map[string]Eviction
}

// Evictions asks the scheduler, on the run loop, what starting each target
// would stop right now. The run loop can be busy for a long time (an unload
// stops processes on it), so ctx bounds the wait. It returns an error once
// the router is shutting down.
func (b *baseRouter) Evictions(ctx context.Context, targets ...string) (map[string]Eviction, error) {
	if b.shuttingDown.Load() {
		return nil, fmt.Errorf("%s is shutting down", b.name)
	}
	req := evictionsReq{targets: targets, respond: make(chan map[string]Eviction, 1)}
	select {
	case b.evictionsCh <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.runDone:
		return nil, fmt.Errorf("%s is shutting down", b.name)
	}
	select {
	case evictions := <-req.respond:
		return evictions, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *baseRouter) runControl(ctx context.Context, fn func()) error {
	if b.shuttingDown.Load() {
		return fmt.Errorf("%s is shutting down", b.name)
	}
	done := make(chan struct{})
	select {
	case b.controlCh <- func() { fn(); close(done) }:
	case <-ctx.Done():
		return ctx.Err()
	case <-b.runDone:
		return fmt.Errorf("%s is shutting down", b.name)
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		<-done
		return ctx.Err()
	}
}

func (b *baseRouter) PlacementStatus(ctx context.Context) (status scheduler.ManualPlacementStatus, err error) {
	var resultErr error
	err = b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface {
			PlacementStatus() (scheduler.ManualPlacementStatus, error)
		})
		if !ok {
			resultErr = fmt.Errorf("manual placement is not enabled")
			return
		}
		status, resultErr = controller.PlacementStatus()
	})
	if err == nil {
		err = resultErr
	}
	return
}

func (b *baseRouter) UnloadModelsIfIdle(ctx context.Context, targets []string) ([]string, error) {
	var blockers []string
	var resultErr error
	err := b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface {
			UnloadIfIdle([]string, time.Duration) []string
		})
		if !ok {
			resultErr = fmt.Errorf("scheduler cannot unload models atomically")
			return
		}
		blockers = controller.UnloadIfIdle(targets, 0)
	})
	if err != nil {
		return nil, err
	}
	return blockers, resultErr
}

func (b *baseRouter) UpdatePlacementPolicy(ctx context.Context, model string, policy scheduler.PlacementPolicy) error {
	var resultErr error
	runErr := b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface {
			UpdatePlacementPolicy(string, scheduler.PlacementPolicy) error
		})
		if !ok {
			resultErr = fmt.Errorf("manual placement is not enabled")
			return
		}
		resultErr = controller.UpdatePlacementPolicy(model, policy)
	})
	if runErr != nil {
		return runErr
	}
	return resultErr
}

func (b *baseRouter) ReassignPlacementRequest(ctx context.Context, id string, revision uint64, model, mode string, gpus []string) (status scheduler.ManualRequestStatus, err error) {
	var resultErr error
	err = b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface {
			ReassignPlacementRequest(string, uint64, string, string, []string) (scheduler.ManualRequestStatus, error)
		})
		if !ok {
			resultErr = fmt.Errorf("manual placement is not enabled")
			return
		}
		status, resultErr = controller.ReassignPlacementRequest(id, revision, model, mode, gpus)
	})
	if err == nil {
		err = resultErr
	}
	return
}

func (b *baseRouter) PreviewPlacementMove(ctx context.Context, model string, target []string) (impact map[string]any, err error) {
	var resultErr error
	err = b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface {
			PreviewPlacementMove(string, []string) (map[string]any, error)
		})
		if !ok {
			resultErr = fmt.Errorf("manual placement is not enabled")
			return
		}
		impact, resultErr = controller.PreviewPlacementMove(model, target)
	})
	if err == nil {
		err = resultErr
	}
	return
}

func (b *baseRouter) ApplyPlacementMove(ctx context.Context, model string, target []string) error {
	var resultErr error
	runErr := b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface{ ApplyPlacementMove(string, []string) error })
		if !ok {
			resultErr = fmt.Errorf("manual placement is not enabled")
			return
		}
		resultErr = controller.ApplyPlacementMove(model, target)
	})
	if runErr != nil {
		return runErr
	}
	return resultErr
}

func (b *baseRouter) CancelPlacementMove(ctx context.Context, model string) error {
	var resultErr error
	runErr := b.runControl(ctx, func() {
		controller, ok := b.schedule.(interface{ CancelPlacementMove(string) error })
		if !ok {
			resultErr = scheduler.ErrManualPlacementDisabled
			return
		}
		resultErr = controller.CancelPlacementMove(model)
	})
	if runErr != nil {
		return runErr
	}
	return resultErr
}

func (b *baseRouter) Shutdown(timeout time.Duration) error {
	if !b.shuttingDown.CompareAndSwap(false, true) {
		return fmt.Errorf("%s shutdown already in progress", b.name)
	}
	req := shutdownReq{timeout: timeout, respond: make(chan error, 1)}
	select {
	case b.shutdownCh <- req:
	case <-b.runDone:
		return nil
	}
	return <-req.respond
}

func (b *baseRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if b.shuttingDown.Load() {
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return
	}
	if placementMode(b.config) {
		for _, flag := range []string{auth.FlagGPU, auth.FlagContextTokens} {
			if auth.HeaderFlagRefused(req, flag) {
				swaputil.SendResponse(w, req, http.StatusForbidden,
					fmt.Sprintf("forbidden: x-llama-swap-%s requires a credential with allowHeaderFlag: %s", flag, flag))
				return
			}
		}
	}
	placementModeOverride, gpuUUIDs, overrideStatus, overrideErr := placementGPUOverride(req, placementMode(b.config))
	if overrideErr != nil {
		swaputil.SendResponse(w, req, overrideStatus, overrideErr.Error())
		return
	}

	data, err := swaputil.FetchContext(req, b.config)
	if err != nil {
		swaputil.SendError(w, req, err)
		return
	}

	// The context override header is a placement control. Consume it on every
	// placement request, even when the model disables overrides, so it can
	// never leak to an upstream. Only a credential with the context-tokens
	// flag grant may set it; the
	// accepted count travels to the scheduler in HandlerReq and becomes part
	// of the process signature, so a request can only share a process planned
	// for the same context.
	contextTokens := 0
	if placementMode(b.config) {
		maxTokens := placementContextLimit(b.config.Models, data.ModelID)
		tokens, status, err := placementContextRefusal(req, maxTokens)
		if err != nil {
			swaputil.SendResponse(w, req, status, err.Error())
			return
		}
		contextTokens = tokens
	}

	// Ignored websocket connections are deliberately kept outside the
	// scheduler: they cannot start or queue a model, consume concurrency, or
	// prevent another request from swapping the process out. A process may stop
	// immediately after this readiness check; dropping that websocket is the
	// intended tradeoff of opting out of lifecycle tracking.
	if swaputil.ShouldIgnoreWebsocket(req, b.config) {
		p, ok := b.processes[data.ModelID]
		if !ok {
			swaputil.SendError(w, req, scheduler.ErrModelNotFound)
			return
		}
		if p.State() != process.StateReady {
			swaputil.SendResponse(w, req, http.StatusConflict,
				fmt.Sprintf("model %s is not loaded; ignored websocket requests cannot start it", data.ModelID))
			return
		}
		setLocalHint(req, p)
		p.ServeHTTP(w, req)
		return
	}

	requestSequence := b.requestSequence.Add(1)
	hr := scheduler.HandlerReq{
		Model:         data.ModelID,
		Ctx:           req.Context(),
		ContextTokens: contextTokens,
		RequestID:     fmt.Sprintf("r-%016x", requestSequence),
		Revision:      1,
		Sequence:      requestSequence,
		Inference:     placementMode(b.config) && placementInferenceRequest(req),
		Client:        req.UserAgent(),
		PlacementMode: placementModeOverride,
		GPUUUIDs:      gpuUUIDs,
		// Unbuffered: a successful send on Respond proves the waiter is
		// alive and consuming. grant() relies on this to avoid handing a
		// handleFunc to a cancelled waiter and leaking the inFlight count.
		Admit:      make(chan error, 1),
		Respond:    make(chan scheduler.HandlerResp),
		PositionCh: make(chan int, 1),
	}

	select {
	case b.handlerCh <- hr:
	case <-req.Context().Done():
		return
	case <-b.shutdownCtx.Done():
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return
	}

	var admissionErr error
	select {
	case admissionErr = <-hr.Admit:
	case <-req.Context().Done():
		select {
		case b.cancelCh <- hr:
		case <-b.shutdownCtx.Done():
		}
		return
	case <-b.shutdownCtx.Done():
		swaputil.SendError(w, req, fmt.Errorf("%s is shutting down", b.name))
		return
	}
	if admissionErr != nil {
		swaputil.SendError(w, req, admissionErr)
		return
	}

	isModelReady := false
	if p, ok := b.processes[data.ModelID]; ok {
		isModelReady = p.State() == process.StateReady
	}
	shouldShowLoading := data.Streaming && data.SendLoadingState && isLoadingPath(req.URL.Path) && !isModelReady

	var lw *loadingWriter
	cancelLoad := func() {}
	if shouldShowLoading {
		var swapCtx context.Context
		swapCtx, cancelLoad = context.WithCancel(req.Context())
		lw = newLoadingWriter(b.logger, data.ModelID, w, req)
		go lw.start(swapCtx)
		go func() {
			for {
				select {
				case pos := <-hr.PositionCh:
					lw.setUpdate(fmt.Sprintf("Queue position: #%d", pos))
				case <-swapCtx.Done():
					return
				}
			}
		}()
	}

	// finishLoading stops the loading stream and fences its goroutine off from
	// the ResponseWriter before the real handler (or ServeHTTP's return)
	// reclaims it. release() must run even when waitForCompletion times out:
	// otherwise a still-streaming goroutine flushes a finalized response and
	// panics on the recycled *bufio.Writer.
	//
	// A non-nil streamErr is framed into the stream first, while writes still
	// reach the client: the 200 is already committed, so this is the only way
	// the error can be reported at all.
	finishLoading := func(streamErr error) {
		cancelLoad()
		if lw != nil {
			lw.waitForCompletion(1 * time.Second)
			if streamErr != nil {
				lw.sendError(streamErr)
			}
			lw.release()
		}
	}

	// reportError sends err as a normal error response, for the paths where no
	// loading stream was live to carry it in-band. When one was, finishLoading
	// has already framed it into the stream and a second report would append a
	// bare JSON line that SSE parsers discard.
	reportError := func(err error) {
		if lw == nil {
			swaputil.SendError(w, req, err)
		}
	}

	var resp scheduler.HandlerResp
	select {
	case resp = <-hr.Respond:
		// Pass the dispatch error in so it is framed into the stream before
		// release fences the writer; a nil error just ends the stream.
		finishLoading(resp.Err)
	case <-req.Context().Done():
		// The client is gone, so there is nobody to report to.
		finishLoading(nil)
		// Notify the scheduler so it can prune this request from its queue
		// and swap waiters. Without this, a queued request whose client left
		// would sit in the scheduler until drainQueue eventually starts a
		// wasted model load for it.
		select {
		case b.cancelCh <- hr:
		case <-b.shutdownCtx.Done():
		}
		return
	case <-b.shutdownCtx.Done():
		shutdownErr := fmt.Errorf("%s is shutting down", b.name)
		finishLoading(shutdownErr)
		reportError(shutdownErr)
		return
	}

	if resp.Err != nil {
		reportError(resp.Err)
		return
	}
	resp.HandleFunc(w, req)
}
