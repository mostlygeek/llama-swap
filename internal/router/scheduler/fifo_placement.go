package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// PlacementModel is the typed configuration for one canonical logical ID in
// placement mode. Request is the physical demand handed to the F1 planner; its
// LogicalID is forced to the map key. Protected keeps a resident out of
// automatic eviction by the planner.
type PlacementModel struct {
	Request   Request
	Protected bool
	Policy    PlacementPolicy
	Slots     int
	// MaxReplicas opts into a second replica of this logical model. Zero (or
	// one) is the legacy single-copy behavior; values above two are rejected
	// at EnablePlacement.
	MaxReplicas int
	// ReplicaMinSavings is the minimum measured ETA reduction required before
	// starting an opportunistic copy. ReplicaQueueThreshold enables an
	// explicitly experimental fallback when timing samples are unavailable.
	ReplicaMinSavings     time.Duration
	ReplicaQueueThreshold int
	ReplicaTTL            time.Duration
	// TTL is the idle time after the last completed request before this
	// model's instance may be unloaded automatically. Zero disables it and a
	// protected model is never unloaded by TTL.
	TTL time.Duration
	// UnloadTimeout is the graceful stop timeout used by an automatic TTL
	// unload. Zero means no grace.
	UnloadTimeout time.Duration
}

// replicaKeySuffix marks the private physical key of a second replica.
const replicaKeySuffix = "#replica"

const placementDemandTau = 120 * time.Second
const placementDemandRetentionWindow = 60 * time.Second

// ReplicaKey returns the deterministic private physical key of the second
// replica of logicalID. The first copy keeps logicalID itself as its key, and
// clients can never request this key: EnablePlacement rejects any canonical ID
// or alias that collides with it.
func ReplicaKey(logicalID string) string {
	return logicalID + replicaKeySuffix
}

// PlacementConfig is the explicit opt-in for FIFO placement mode. It is
// installed with FIFO.EnablePlacement; production configuration is
// deliberately not wired yet, so legacy routers never see it.
//
// Clock and GPUs are injected so tests are deterministic. GPUs is a
// nonblocking callback: it runs on the scheduler's serialized event loop and
// its result is treated as immutable (the scheduler copies it). In placement
// mode every process ID is a physical key derived from a canonical ID (the
// canonical ID itself, or ReplicaKey for a second copy); Aliases maps client
// request names to canonical IDs.
type PlacementConfig struct {
	Models            map[string]PlacementModel
	Aliases           map[string]string
	Clock             func() time.Time
	GPUs              func() []GPU
	InstanceMemory    func() map[string]map[string]int64
	GPUStartBlocked   func(modelID, gpuUUID string) bool
	EvictionPolicy    string
	UtilizationMaxAge time.Duration
	// QueueTimeout bounds how long an admitted request may wait, including
	// its load time, before it is resolved with PlacementTimeoutError. Zero
	// disables the deadline.
	QueueTimeout time.Duration
	// StopTimeout bounds the synchronous stop of placement victims. Zero uses the default.
	StopTimeout time.Duration
	// MaxQueuedRequestsPerModel is the maximum number of requests that may
	// wait in the queue for a logical model, in addition to the active
	// concurrencyLimit * maxReplicas slots. Default 10; must be nonnegative.
	MaxQueuedRequestsPerModel int
	// EstimateReplicaETA overrides the pure default with an injected estimator.
	// It receives only scheduler-observed queue and service durations.
	EstimateReplicaETA func(active, queued, limit int, loadTime, serviceTime time.Duration) (primaryETA, replicaETA time.Duration, ok bool)
}

// placementResident is the scheduler's own accounting for one canonical ID. A
// load is recorded here before StartPlacement runs, so every serialized event
// after it sees the committed capacity. It stays recorded until OnSwapDone (or
// unload/shutdown) even when all its waiters cancel.
type placementResident struct {
	key           string
	logicalID     string
	signature     ProcessSignature
	vector        []int64
	state         InstanceState
	protected     bool
	transitioning bool
	committed     bool
	generation    uint64
	lastActive    time.Time
	// ttlRetry postpones the next automatic unload after a stop that did not
	// settle, so an unreachable process cannot spin the placement timer.
	ttlRetry     time.Time
	loadStarted  time.Time
	draining     bool
	drainFor     string
	drainRetry   time.Time
	serviceTime  time.Duration
	serviceCount int
}

type replicaTiming struct {
	load, service   time.Duration
	loads, services int
}

// placementClaim is the single FIFO request allowed to hold future capacity
// for a large load that cannot start yet (D06/D10/P06). It is logical only: it
// is never added to a Snapshot, so it neither consumes nor frees VRAM and can
// never make available bytes look positive.
type placementClaim struct {
	// respond identifies the owning request. Only requests with a reply
	// channel can own a claim, matching the deadline bookkeeping.
	respond chan HandlerResp
	// canonical is the owner's configured logical model.
	canonical string
	// need maps a GPU UUID to the bytes the owner's complete request vector
	// requires there. For single-GPU demand every viable alternative is kept,
	// because the owner may land on any one of them.
	need map[string]int64
}

type contextTransition struct {
	respond   chan HandlerResp
	residents []string
}

type placementServiceStart struct {
	physical string
	at       time.Time
}

// placementState is immutable config plus the mutable resident accounting. It
// is owned by FIFO and touched only on the serialized event loop.
type placementState struct {
	cfg         PlacementConfig
	planner     PhysicalPlanner
	effects     PlacementEffects
	residents   map[string]*placementResident
	learned     map[learnedMemoryKey]int64
	demand      map[string]float64
	demandAt    map[string]time.Time
	unaccounted bool
	// claim is the one progressive-reservation owner. Only one request may
	// own a claim so two waiters can never reserve each other's GPUs.
	claim *placementClaim
	// logicalByPhysical maps every physical instance key back to its canonical
	// logical ID. It outlives a resident while served requests still finish.
	logicalByPhysical map[string]string
	// gpuOrder is the GPU UUID order frozen at EnablePlacement. Every later
	// snapshot is normalized to it so vectors recorded for one resident keep
	// their meaning even when the injected callback reorders its result.
	gpuOrder []string
	// deadlines maps an admitted request's reply channel to its absolute
	// placement deadline. Entries are deleted as soon as the request is
	// granted, errored or cancelled, so no waiter outlives its queue entry.
	deadlines          map[chan HandlerResp]placementDeadline
	arrivals           map[chan HandlerResp]time.Time
	contextTransitions map[string]contextTransition
	pendingEvictions   map[chan HandlerResp]bool
	stoppingVictims    map[string]bool
	placementRetryAt   time.Time
	timings            map[string]replicaTiming
	serviceStarts      map[string]placementServiceStart
	moves              map[string]PlacementPolicy
	manualRequests     map[string]ManualRequestStatus
	manualRequestOrder []string
}

type learnedMemoryKey struct {
	signature ProcessSignature
	gpuUUID   string
}

// EnablePlacement opts an otherwise ordinary FIFO into placement mode. It is
// intentionally an explicit method rather than a config.yaml option: F2 is a
// first vertical slice and the legacy StartSwap scheduler stays the default.
func (s *FIFO) EnablePlacement(cfg PlacementConfig) error {
	if s.placement != nil {
		return fmt.Errorf("%s: placement already enabled", s.name)
	}
	effects, ok := s.effects.(PlacementEffects)
	if !ok {
		return fmt.Errorf("%s: placement requires Effects with StartPlacement", s.name)
	}
	if cfg.Clock == nil || cfg.GPUs == nil {
		return fmt.Errorf("%s: placement requires a clock and a GPU snapshot callback", s.name)
	}
	if len(cfg.Models) == 0 {
		return fmt.Errorf("%s: placement requires at least one canonical model", s.name)
	}
	if cfg.QueueTimeout < 0 {
		return fmt.Errorf("%s: placement queue timeout must not be negative", s.name)
	}
	if cfg.EvictionPolicy != "" && cfg.EvictionPolicy != "lru" && cfg.EvictionPolicy != "demand" {
		return fmt.Errorf("%s: placement eviction policy must be lru or demand", s.name)
	}
	if cfg.EvictionPolicy == "" {
		cfg.EvictionPolicy = "lru"
	}
	if cfg.MaxQueuedRequestsPerModel < 0 {
		return fmt.Errorf("%s: placement maximum queued requests must not be negative", s.name)
	}
	gpus := cfg.GPUs()
	if len(gpus) == 0 {
		return fmt.Errorf("%s: placement GPU snapshot has no GPUs", s.name)
	}
	gpuOrder := make([]string, len(gpus))
	seenGPU := make(map[string]bool, len(gpus))
	for i, gpu := range gpus {
		if gpu.UUID == "" {
			return fmt.Errorf("%s: placement GPU snapshot has an empty UUID", s.name)
		}
		if seenGPU[gpu.UUID] {
			return fmt.Errorf("%s: placement GPU snapshot has duplicate UUID %q", s.name, gpu.UUID)
		}
		seenGPU[gpu.UUID] = true
		gpuOrder[i] = gpu.UUID
	}

	for id, model := range cfg.Models {
		if id == "" {
			return fmt.Errorf("%s: placement canonical ID is empty", s.name)
		}
		if model.Request.LogicalID != "" && model.Request.LogicalID != id {
			return fmt.Errorf("%s: model %q request logical ID %q does not match canonical ID", s.name, id, model.Request.LogicalID)
		}
		if model.Request.Single < 0 {
			return fmt.Errorf("%s: model %q has negative single-GPU demand", s.name, id)
		}
		if model.Request.Single == 0 && model.Request.Split == nil {
			return fmt.Errorf("%s: model %q has no memory demand", s.name, id)
		}
		if model.Request.Split != nil {
			if len(model.Request.Split) != len(gpus) {
				return fmt.Errorf("%s: model %q split vector has %d entries, want %d", s.name, id, len(model.Request.Split), len(gpus))
			}
			positive := 0
			for _, bytes := range model.Request.Split {
				if bytes < 0 {
					return fmt.Errorf("%s: model %q split vector has a negative entry", s.name, id)
				}
				if bytes > 0 {
					positive++
				}
			}
			if positive < 2 {
				return fmt.Errorf("%s: model %q split vector must span at least two GPUs", s.name, id)
			}
		}
		if model.MaxReplicas < 0 || model.MaxReplicas > 2 {
			return fmt.Errorf("%s: model %q MaxReplicas %d is not 0, 1, or 2", s.name, id, model.MaxReplicas)
		}
		if model.TTL < 0 {
			return fmt.Errorf("%s: model %q TTL must not be negative", s.name, id)
		}
		if model.UnloadTimeout < 0 {
			return fmt.Errorf("%s: model %q unload timeout must not be negative", s.name, id)
		}
		if model.ReplicaMinSavings < 0 || model.ReplicaQueueThreshold < 0 || model.ReplicaTTL < 0 {
			return fmt.Errorf("%s: model %q replica savings, queue threshold, and TTL must not be negative", s.name, id)
		}
	}
	for alias, canonical := range cfg.Aliases {
		if alias == "" || canonical == "" {
			return fmt.Errorf("%s: placement alias has an empty alias or canonical ID", s.name)
		}
		if _, ok := cfg.Models[canonical]; !ok {
			return fmt.Errorf("%s: alias %q targets unknown canonical ID %q", s.name, alias, canonical)
		}
		if _, isCanonical := cfg.Models[alias]; isCanonical {
			return fmt.Errorf("%s: alias %q collides with a canonical ID", s.name, alias)
		}
	}
	for id, model := range cfg.Models {
		if model.MaxReplicas < 2 {
			continue
		}
		replica := ReplicaKey(id)
		if _, ok := cfg.Models[replica]; ok {
			return fmt.Errorf("%s: replica key %q for model %q collides with a canonical ID", s.name, replica, id)
		}
		if _, ok := cfg.Aliases[replica]; ok {
			return fmt.Errorf("%s: replica key %q for model %q collides with an alias", s.name, replica, id)
		}
	}

	p := &placementState{
		cfg:                cfg,
		planner:            PhysicalPlanner{UtilizationMaxAge: cfg.UtilizationMaxAge, EvictionPolicy: cfg.EvictionPolicy},
		effects:            effects,
		residents:          make(map[string]*placementResident),
		learned:            make(map[learnedMemoryKey]int64),
		demand:             make(map[string]float64),
		demandAt:           make(map[string]time.Time),
		logicalByPhysical:  make(map[string]string),
		gpuOrder:           gpuOrder,
		deadlines:          make(map[chan HandlerResp]placementDeadline),
		arrivals:           make(map[chan HandlerResp]time.Time),
		contextTransitions: make(map[string]contextTransition),
		pendingEvictions:   make(map[chan HandlerResp]bool),
		stoppingVictims:    make(map[string]bool),
		timings:            make(map[string]replicaTiming),
		serviceStarts:      make(map[string]placementServiceStart),
		moves:              make(map[string]PlacementPolicy),
		manualRequests:     make(map[string]ManualRequestStatus),
	}
	s.placement = p

	// Any process already running when placement is enabled lacks verifiable
	// physical accounting: the scheduler cannot know its VRAM vector. Reject
	// every non-stopped process, even one whose ID maps to a configured model,
	// instead of seeding a nil vector that would poison later plans.
	for id, state := range s.physicalRunningModels() {
		if stoppedProcess(state) {
			continue
		}
		s.placement = nil
		return fmt.Errorf("%s: unaccounted running model %q in placement mode", s.name, id)
	}
	return nil
}

// canonical resolves a request model ID to its configured canonical ID. An
// unknown ID must never be served in opt-in mode: that would be an
// unaccounted model.
func (p *placementState) canonical(modelID string) string {
	if _, ok := p.cfg.Models[modelID]; ok {
		return modelID
	}
	if canonical, ok := p.cfg.Aliases[modelID]; ok {
		return canonical
	}
	return ""
}

// gpuSnapshot reads the injected callback and normalizes its result to the
// UUID order frozen at EnablePlacement. ok is false when the inventory no
// longer matches: an empty, missing, changed or duplicate ID. Callers must not
// plan, grant or launch on an invalid inventory.
func (p *placementState) gpuSnapshot() ([]GPU, bool) {
	gpus := p.cfg.GPUs()
	if len(gpus) != len(p.gpuOrder) {
		return nil, false
	}
	byUUID := make(map[string]GPU, len(gpus))
	for _, gpu := range gpus {
		if gpu.UUID == "" {
			return nil, false
		}
		if _, duplicate := byUUID[gpu.UUID]; duplicate {
			return nil, false
		}
		byUUID[gpu.UUID] = gpu
	}
	ordered := make([]GPU, len(p.gpuOrder))
	for i, uuid := range p.gpuOrder {
		gpu, ok := byUUID[uuid]
		if !ok {
			return nil, false
		}
		ordered[i] = gpu
	}
	return ordered, true
}

// placementRunningModels is the optional Effects extension used in placement
// mode. The router's public RunningModels list hides replica processes, so a
// placement-aware router reports the complete physical set here instead.
type placementRunningModels interface {
	PlacementRunningModels() map[string]process.ProcessState
}

// physicalRunningModels prefers the placement-aware snapshot and falls back to
// the public list for routers that do not implement it.
func (s *FIFO) physicalRunningModels() map[string]process.ProcessState {
	if provider, ok := s.effects.(placementRunningModels); ok {
		return provider.PlacementRunningModels()
	}
	return s.effects.RunningModels()
}

// reqCancelled reports whether the caller has gone away. A nil context is
// treated as live because it can never be cancelled.
func reqCancelled(req HandlerReq) bool {
	done := reqDone(req)
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// placementClaimOwns reports whether req is the current claim owner.
func (s *FIFO) placementClaimOwns(req HandlerReq) bool {
	claim := s.placement.claim
	return claim != nil && req.Respond != nil && claim.respond == req.Respond
}

// releasePlacementClaim drops the claim when req owns it. It is idempotent and
// reports whether a claim was released, so every resolving path releases the
// owner exactly once.
func (s *FIFO) releasePlacementClaim(req HandlerReq) bool {
	if !s.placementClaimOwns(req) {
		return false
	}
	s.placement.claim = nil
	return true
}

// syncPlacementClaim drops a claim whose owner is no longer queued. A cancel,
// deadline, unload or shutdown removes the request first, and this is the one
// place that notices it afterwards.
func (s *FIFO) syncPlacementClaim() {
	claim := s.placement.claim
	if claim == nil {
		return
	}
	for _, queued := range s.queued {
		if queued.Respond == claim.respond {
			return
		}
	}
	s.placement.claim = nil
}

// placementClaimNeed derives the conservative GPU set and full-vector bytes an
// owner is waiting for. A single-GPU request may land on any alternative that
// is still viable once unprotected residents leave, so every viable deficit
// GPU is claimed with the full single demand. A split request is indivisible,
// so every positive entry of its exact vector is claimed. Reservations and
// committed loads are ignored on purpose: they are transient, and waiting
// through them is what reserves the future.
func placementClaimNeed(req Request, decision Decision, snapshot Snapshot) map[string]int64 {
	need := make(map[string]int64)
	if req.Single > 0 {
		protected := make([]int64, len(snapshot.GPUs))
		for _, inst := range snapshot.Instances {
			if inst.Protected {
				addVector(protected, inst.Vector)
			}
		}
		viable := make(map[string]bool, len(snapshot.GPUs))
		for i, gpu := range snapshot.GPUs {
			usable := subClamp(subClamp(subClamp(gpu.Capacity, gpu.Margin), gpu.External), protected[i])
			if usable >= req.singleForGPU(i) {
				viable[gpu.UUID] = true
			}
		}
		deficits := decision.Deficit
		if decision.Reason == ReasonRetainedByDemand && len(deficits) == 0 {
			_, avail := placementResources(snapshot)
			deficits = requestDeficit(snapshot, avail, req)
		}
		for _, deficit := range deficits {
			for i, gpu := range snapshot.GPUs {
				if deficit.Bytes > 0 && gpu.UUID == deficit.GPU && viable[gpu.UUID] {
					need[gpu.UUID] = req.singleForGPU(i)
					break
				}
			}
		}
	}
	if req.Split != nil {
		for i, bytes := range req.Split {
			if bytes <= 0 {
				continue
			}
			uuid := snapshot.GPUs[i].UUID
			if need[uuid] < bytes {
				need[uuid] = bytes
			}
		}
	}
	return need
}

// claimableWait reports whether decision is a capacity wait that future
// capacity could resolve. Compatible-instance waits are excluded: they already
// have a process and must not hold GPUs hostage.
func claimableWait(decision Decision) bool {
	if decision.Action != ActionWait {
		return false
	}
	switch decision.Reason {
	case ReasonTemporaryCapacity, ReasonExternalPressure, ReasonReservationPressure, ReasonRetainedByDemand:
		return true
	default:
		return false
	}
}

// placementClaimNeedFor replans one queued request and returns the claim it
// would hold, or nil when it is not a capacity wait.
func (s *FIFO) placementClaimNeedFor(req HandlerReq, now time.Time) map[string]int64 {
	canonical := s.placement.canonical(req.Model)
	if canonical == "" {
		return nil
	}
	model, ok := s.placement.cfg.Models[canonical]
	if !ok {
		return nil
	}
	decision, inventoryOK := s.placementPlanForRequest(req, canonical, now)
	if req.RequestID != "" {
		destination := strings.Join(decision.GPUs, ",")
		if decision.Action == ActionReuse {
			destination = decision.Instance
		}
		s.updateManualRequest(req, "pending", destination, string(decision.Reason)+": "+decision.Detail)
	}
	if !inventoryOK || !claimableWait(decision) {
		return nil
	}
	snapshot, snapshotOK := s.placementSnapshot()
	if !snapshotOK {
		return nil
	}
	return placementClaimNeed(model.Request, decision, snapshot)
}

// ensurePlacementClaim keeps exactly one owner: the head of the FIFO queue
// while its fresh plan is a future-feasible capacity wait. An existing owner
// is never replaced; its need is refreshed from the current snapshot so
// capacity that appears elsewhere is reflected.
func (s *FIFO) ensurePlacementClaim(now time.Time) {
	p := s.placement
	if len(s.queued) == 0 {
		p.claim = nil
		return
	}
	head := s.queued[0]
	if p.claim != nil {
		if p.claim.respond == head.Respond {
			p.claim.need = s.placementClaimNeedFor(head, now)
		}
		return
	}
	if head.Respond == nil {
		return
	}
	need := s.placementClaimNeedFor(head, now)
	if len(need) == 0 {
		return
	}
	p.claim = &placementClaim{
		respond:   head.Respond,
		canonical: p.canonical(head.Model),
		need:      need,
	}
}

// refreshPlacementClaim updates the owner's need from a freshly computed
// decision. A non-claimable decision leaves an empty need: it blocks nothing,
// but the single owner is kept until its request resolves.
func (s *FIFO) refreshPlacementClaim(req HandlerReq, decision Decision) {
	claim := s.placement.claim
	if claim == nil || req.Respond == nil || claim.respond != req.Respond {
		return
	}
	if !claimableWait(decision) {
		claim.need = nil
		return
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return
	}
	claim.need = placementClaimNeed(s.placement.cfg.Models[claim.canonical].Request, decision, snapshot)
}

// placementClaimBlocks reports whether decision would consume a GPU reserved
// for the claim owner. Only complete loads are blocked: reuse of an existing
// ready resident and loads on disjoint GPUs stay admissible, and the owner is
// never blocked by its own claim.
func (s *FIFO) placementClaimBlocks(req HandlerReq, decision Decision) bool {
	claim := s.placement.claim
	if claim == nil || decision.Action != ActionLoad {
		return false
	}
	if req.Respond != nil && req.Respond == claim.respond {
		return false
	}
	for _, uuid := range decision.GPUs {
		if claim.need[uuid] > 0 {
			return true
		}
	}
	return false
}

// onRequestPlacement runs the placement decision tree on the serialized event
// loop. It reuses FIFO's queue, active swaps, generation counter, in-flight
// counts, grants and admission handshake.
func (s *FIFO) onRequestPlacement(req HandlerReq) {
	s.tryPlacement(req, false)
}

// tryPlacement resolves identity, reserves one serving slot, then plans. When
// alreadyAdmitted is true the slot was reserved by an earlier queue insertion
// and must not be reserved again.
func (s *FIFO) tryPlacement(req HandlerReq, alreadyAdmitted bool) {
	p := s.placement
	// Keep the current head's future capacity current before a newcomer is
	// planned: a request queued earlier must not lose a GPU that just became
	// available to it.
	s.ensurePlacementClaim(p.cfg.Clock())
	canonical := p.canonical(req.Model)
	if canonical == "" {
		if alreadyAdmitted {
			s.grantError(req, ErrModelNotFound)
		} else {
			s.rejectAdmission(req, ErrModelNotFound)
		}
		return
	}
	if !alreadyAdmitted {
		if !s.admitCanonical(req, canonical) {
			return
		}
		s.recordPlacementDeadline(req, p.cfg.Clock())
		if p.cfg.EvictionPolicy == "demand" {
			s.recordPlacementDemand(canonical, p.cfg.Clock())
		}
	}
	if req.RequestID != "" {
		if _, exists := p.manualRequests[req.RequestID]; !exists {
			p.manualRequestOrder = append(p.manualRequestOrder, req.RequestID)
		}
		p.manualRequests[req.RequestID] = ManualRequestStatus{ID: req.RequestID, Revision: req.Revision, Model: req.Model, Client: req.Client, State: "pending"}
		s.pruneManualRequestHistory()
	}
	// The caller may have disconnected right after admission, before a
	// delayed OnCancel reaches the scheduler. Drop it now instead of holding
	// its slot or starting work for nobody.
	if reqCancelled(req) {
		s.logger.Debugf("%s: dropping cancelled request for %s after admission", s.name, canonical)
		s.forgetPlacementDeadline(req)
		s.releaseContextTransition(req)
		s.release(canonical)
		s.updateManualRequest(req, "cancelled", "", "client cancelled before dispatch")
		return
	}
	if _, moving := p.moves[canonical]; moving {
		s.enqueue(req)
		return
	}
	if len(s.queued) > 0 {
		s.enqueue(req)
		s.drainQueuePlacement()
		return
	}

	now := p.cfg.Clock()
	s.reconcileResidents(now)
	if p.unaccounted {
		s.logger.Debugf("%s: queuing request for %s (unaccounted resident, deferring)", s.name, canonical)
		s.enqueue(req)
		return
	}
	if wait, handled := s.prepareContextTransition(req, canonical, now); handled {
		if wait {
			s.enqueue(req)
		}
		return
	}

	decision, inventoryOK := s.placementPlanForRequest(req, canonical, now)
	if !inventoryOK {
		s.logger.Debugf("%s: queuing request for %s (GPU inventory changed since enable)", s.name, canonical)
		s.enqueue(req)
		return
	}
	if s.resolvePlacement(req, canonical, decision, now, len(s.queued) == 0) {
		empty := len(s.queued) == 0
		s.enqueue(req)
		drained := s.reconcileReplicaDrains(now)
		if empty {
			s.ensurePlacementClaim(now)
		}
		if drained {
			s.drainQueuePlacement()
		}
	} else {
		s.releaseContextTransition(req)
	}
}

// resolvePlacement coalesces a request onto an in-flight load while that
// physical instance has spare concurrency, otherwise it acts on the plan. A
// ready spare is always acted on first: reuse is not blocked by another copy
// that is still loading. It reports whether req must stay queued.
func (s *FIFO) resolvePlacement(req HandlerReq, canonical string, decision Decision, now time.Time, allowReplica bool) bool {
	if s.expiredPlacementWaiter(req, now) {
		return false
	}
	if decision.Action != ActionReuse {
		// A request may only ride a load planned for the same context. Joining
		// a different one would serve it with the wrong context, and the
		// resident must not be changed in place.
		if sw, physical := s.placementLoadFor(canonical, decision.Instance); sw != nil && sw.placement.Context == decision.Context && s.requestCanJoinLoad(req, sw, physical, canonical) {
			if s.canJoinPlacementLoad(sw, physical, canonical) {
				s.logger.Debugf("%s: coalescing request for %s onto load %s (%d waiters)", s.name, canonical, physical, len(sw.waiters)+1)
				sw.waiters = append(sw.waiters, req)
				return false
			}
			s.logger.Debugf("%s: queuing request for %s (load %s at concurrency limit)", s.name, canonical, physical)
			return true
		}
	}
	return s.applyPlacementDecision(req, canonical, decision, now, allowReplica)
}

// applyPlacementDecision acts on a fresh plan and reports whether the request
// stays in (or returns to) the queue. Eviction plans run through
// applyPlacementEviction; direct single-GPU and split plans are committed here
// as one complete vector.
func (s *FIFO) applyPlacementDecision(req HandlerReq, canonical string, decision Decision, now time.Time, allowReplica bool) bool {
	if reqCancelled(req) {
		s.logger.Debugf("%s: dropping cancelled request for %s before placement action", s.name, canonical)
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		s.updateManualRequest(req, "cancelled", "", "client cancelled before placement action")
		return false
	}
	if s.placementClaimBlocks(req, decision) {
		s.logger.Debugf("%s: queuing %s (GPU reserved by the head request's claim)", s.name, canonical)
		return true
	}
	switch decision.Action {
	case ActionReuse:
		physical := decision.Instance
		if physical == "" {
			physical = canonical
		}
		if s.placementVictimizes(physical) {
			return true
		}
		if _, ok := s.placement.residents[physical]; !ok {
			s.logger.Debugf("%s: queuing %s (reuse target %s has no resident)", s.name, canonical, physical)
			return true
		}
		if s.inFlight[physical] >= s.limit(canonical) {
			s.logger.Debugf("%s: queuing %s (instance %s at concurrency limit)", s.name, canonical, physical)
			return true
		}
		s.grantPhysical(req, physical, canonical)
		return false
	case ActionLoad:
		if s.cfg.SerialLoads && len(s.active) > 0 && placementVectorBytes(decision.Vector) > 2048*(1<<20) {
			return true
		}
		model := s.placement.cfg.Models[canonical]
		if evictionLoad(decision, model) {
			return s.applyPlacementEviction(req, canonical, decision, now)
		}
		if directSingleLoad(decision) {
			secondCopy := s.residentCount(canonical) > 0
			physical := s.replicaKeyForLoad(canonical)
			if physical == "" {
				s.logger.Debugf("%s: queuing %s (replica budget exhausted)", s.name, canonical)
				return true
			}
			if secondCopy && !allowReplica {
				s.logger.Debugf("%s: deferring replica for %s behind older queued demand", s.name, canonical)
				return true
			}
			s.startPlacementLoad(req, canonical, physical, decision, now)
			return false
		}
		if directSplitLoad(decision, model) {
			if _, loading := s.active[canonical]; loading || s.residentCount(canonical) > 0 {
				s.logger.Debugf("%s: queuing %s (a copy is already loading or resident)", s.name, canonical)
				return true
			}
			s.startPlacementLoad(req, canonical, canonical, decision, now)
			return false
		}
		s.logger.Debugf("%s: queuing %s (%s)", s.name, canonical, decision.Reason)
		return true
	case ActionWait:
		s.maybeDrainReplicaFor(canonical, req.ContextTokens, now)
		s.logger.Debugf("%s: queuing %s (%s)", s.name, canonical, decision.Reason)
		return true
	case ActionReject:
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		err := PlacementDecisionError{Model: canonical, Reason: decision.Reason, Detail: decision.Detail}
		s.updateManualRequest(req, "error", "", err.Error())
		s.effects.GrantError(req, err)
		return false
	default:
		return true
	}
}

func placementVectorBytes(vector []int64) int64 {
	var total int64
	for _, bytes := range vector {
		if bytes > 0 {
			total = addClamp(total, bytes)
		}
	}
	return total
}

// positiveVectorEntries counts the GPUs a memory vector actually occupies.
func positiveVectorEntries(vector []int64) int {
	positive := 0
	for _, bytes := range vector {
		if bytes > 0 {
			positive++
		}
	}
	return positive
}

// uniqueStrings reports whether every value is present exactly once and none
// is empty, so a GPU list can be matched against a vector without aliasing.
func uniqueStrings(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

// directSingleLoad is a complete one-GPU load with no victims committed to one
// positive vector entry. The request may also have a split fallback; the
// decision, not the model, proves this load is single-GPU.
func directSingleLoad(decision Decision) bool {
	return decision.Action == ActionLoad &&
		decision.Reason == ReasonDirectSingle &&
		len(decision.GPUs) == 1 &&
		len(decision.Vector) > 0 &&
		len(decision.Victims) == 0 &&
		positiveVectorEntries(decision.Vector) == 1
}

// directSplitLoad is a complete split load: the whole configured vector, one
// distinct GPU per positive entry, no victims and no partial reservation.
func directSplitLoad(decision Decision, model PlacementModel) bool {
	return decision.Action == ActionLoad &&
		decision.Reason == ReasonDirectSplit &&
		model.Request.Split != nil &&
		len(decision.Victims) == 0 &&
		len(decision.GPUs) >= 2 &&
		uniqueStrings(decision.GPUs) &&
		equalVector(decision.Vector, model.Request.Split) &&
		positiveVectorEntries(decision.Vector) == len(decision.GPUs)
}

// startPlacementLoad records the loading instance inside the serialized cycle
// before launching the effect. A canceling last waiter does not remove it: it
// is kept until OnSwapDone, unload or shutdown completes the generation.
func (s *FIFO) startPlacementLoad(req HandlerReq, canonical, physical string, decision Decision, now time.Time) {
	s.startPlacementLoadWaiters([]HandlerReq{req}, canonical, physical, decision, now)
}

// startPlacementLoadWaiters is startPlacementLoad for a group of waiters that
// already hold their logical reservations (a fanout attaches several). Every
// waiter is kept verbatim so its context and deadline survive the load.
func (s *FIFO) startPlacementLoadWaiters(waiters []HandlerReq, canonical, physical string, decision Decision, now time.Time) {
	p := s.placement
	s.nextGeneration++
	var retries uint8
	for _, waiter := range waiters {
		if waiter.placementRetries > retries {
			retries = waiter.placementRetries
		}
	}
	sw := &activeSwap{
		modelID:          physical,
		generation:       s.nextGeneration,
		placementRetries: retries,
		waiters:          append([]HandlerReq(nil), waiters...),
		placement:        &decision,
	}
	s.active[physical] = sw
	model := p.cfg.Models[canonical]
	signature := model.Request.Signature
	signature.Context = decision.Context
	p.residents[physical] = &placementResident{
		key:         physical,
		logicalID:   canonical,
		signature:   signature,
		vector:      append([]int64(nil), decision.Vector...),
		state:       InstanceLoading,
		protected:   model.Protected,
		committed:   true,
		generation:  sw.generation,
		lastActive:  now,
		loadStarted: now,
	}
	p.logicalByPhysical[physical] = canonical
	s.logger.Debugf("%s: starting placement load for %s as %s on %v (generation %d)", s.name, canonical, physical, decision.GPUs, sw.generation)
	sw.cancel = p.effects.StartPlacement(physical, sw.generation, decision)
}

// fanoutReplicaPlan returns the exact direct-single plan for a second copy of a
// just-ready primary when a cold burst is waiting on it. It refuses every case
// where a second process would be unsafe or unfair: replication is not opted
// in, fewer than two live waiters, split-only demand, no spare GPU, stale
// utilization, invalid pressure or inventory, older queued demand, both copies
// already present, or no primary capacity to serve the first waiter.
func (s *FIFO) fanoutReplicaPlan(primary, canonical string, waiters int, now time.Time) (Decision, bool) {
	p := s.placement
	if primary != canonical {
		return Decision{}, false
	}
	// A distributed instance is indivisible: never duplicate it with a
	// single-GPU replica even when the logical model also has a single demand.
	resident := p.residents[primary]
	if resident == nil || positiveVectorEntries(resident.vector) != 1 {
		return Decision{}, false
	}
	model := p.cfg.Models[canonical]
	if model.Policy.Mode == "force" || model.Policy.Mode == "split" {
		return Decision{}, false
	}
	// An overridden context is not duplicated: the override changes the
	// process's real context (and possibly its memory), and changing an
	// existing resident's context is a separate drain/reload task.
	if resident.signature.Context != model.Request.Signature.Context {
		return Decision{}, false
	}
	if model.MaxReplicas < 2 || waiters < 2 {
		return Decision{}, false
	}
	primarySlots := s.limit(canonical) - s.inFlight[primary]
	if primarySlots <= 0 || waiters <= primarySlots {
		return Decision{}, false
	}
	if !s.replicaAdmissionAllowed(canonical, waiters-primarySlots) {
		return Decision{}, false
	}
	if model.Request.Single <= 0 {
		return Decision{}, false
	}
	if s.residentCount(canonical) >= s.replicaCopies(canonical) {
		return Decision{}, false
	}
	replica := ReplicaKey(canonical)
	if _, loading := s.active[replica]; loading {
		return Decision{}, false
	}
	if s.inFlight[replica] > 0 {
		return Decision{}, false
	}
	if len(s.queued) > 0 {
		return Decision{}, false
	}
	s.reconcileResidents(now)
	if p.unaccounted {
		return Decision{}, false
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return Decision{}, false
	}
	model = p.cfg.Models[canonical]
	_, avail := placementResources(snapshot)
	for _, available := range avail {
		if available < 0 {
			return Decision{}, false
		}
	}
	maxAge := p.planner.UtilizationMaxAge
	if maxAge <= 0 {
		maxAge = defaultUtilizationMaxAge
	}
	gpu, ok := fanoutSpareGPU(snapshot, avail, model.Request, now, maxAge)
	if !ok {
		return Decision{}, false
	}
	if p.claim != nil && p.claim.need[snapshot.GPUs[gpu].UUID] > 0 {
		return Decision{}, false
	}
	vector := make([]int64, len(snapshot.GPUs))
	vector[gpu] = model.Request.singleForGPU(gpu)
	return Decision{
		Action:  ActionLoad,
		Reason:  ReasonDirectSingle,
		GPUs:    []string{snapshot.GPUs[gpu].UUID},
		Vector:  vector,
		Context: resident.signature.Context,
	}, true
}

func (s *FIFO) fanoutReplicaPlanForWaiters(primary, canonical string, waiters []HandlerReq, now time.Time) (Decision, bool) {
	model := s.placement.cfg.Models[canonical]
	if model.Policy.Mode == "force" || model.Policy.Mode == "split" {
		return Decision{}, false
	}
	decision, ok := s.fanoutReplicaPlan(primary, canonical, len(waiters), now)
	if !ok {
		return Decision{}, false
	}
	primaryResident := s.placement.residents[primary]
	for _, waiter := range waiters {
		if !s.requestCanUsePlacement(waiter, canonical, primary, primaryResident.vector) ||
			!s.requestCanUsePlacement(waiter, canonical, ReplicaKey(canonical), decision.Vector) {
			return Decision{}, false
		}
	}
	return decision, true
}

// fanoutSpareGPU returns the lowest-ranked GPU that has no resident or
// reservation, is not active, directly fits one single-GPU instance, and has a
// fresh utilization sample. A stale sample makes its load comparison
// untrustworthy, so it is skipped rather than guessed.
func fanoutSpareGPU(snapshot Snapshot, avail []int64, req Request, now time.Time, maxAge time.Duration) (int, bool) {
	for _, gi := range gpuOrder(snapshot) {
		if gpuActive(snapshot, gi) {
			continue
		}
		if avail[gi] < req.singleForGPU(gi) {
			continue
		}
		if gpuHasResidentOrReservation(snapshot, gi) {
			continue
		}
		if !freshUtilization(snapshot.GPUs[gi].Utilization, now, maxAge) {
			continue
		}
		return gi, true
	}
	return 0, false
}

// startPlacementFanout fills every currently free primary slot first, then
// atomically starts the second copy for the remaining waiters, up to that
// process's concurrency limit. Any excess keeps its logical reservation and
// waits in the queue. Every waiter keeps its own context and deadline.
func (s *FIFO) startPlacementFanout(primary, canonical string, live []HandlerReq, decision Decision, now time.Time) {
	replica := ReplicaKey(canonical)
	primarySlots := s.limit(canonical) - s.inFlight[primary]
	if primarySlots > len(live) {
		primarySlots = len(live)
	}
	for _, waiter := range live[:primarySlots] {
		s.grantPhysical(waiter, primary, canonical)
	}

	rest := live[primarySlots:]
	capacity := s.limit(canonical) - s.inFlight[replica]
	if capacity > len(rest) {
		capacity = len(rest)
	}
	s.startPlacementLoadWaiters(rest[:capacity], canonical, replica, decision, now)
	for _, waiter := range rest[capacity:] {
		s.enqueue(waiter)
	}
	s.logger.Debugf("%s: fanning out %s burst: primary serves %d, second copy takes %d, queued %d", s.name, canonical, primarySlots, capacity, len(rest)-capacity)
}

// reconcileResidents drops residents whose processes stopped and accounts for
// residents that appeared through an effect outside this scheduler. A running
// process that maps to no configured canonical ID is flagged so new loads are
// deferred instead of overcommitting VRAM. A known resident that is no longer
// ready when not committed also triggers unaccounted.
//
// Per-resident rules (skip committed entirely):
//   - Delete ONLY when ModelState returns ok and state is Stopped or Shutdown.
//   - If ModelState returns !ok or state != Ready, mark unaccounted (do not delete).
func (s *FIFO) reconcileResidents(now time.Time) {
	p := s.placement
	p.unaccounted = false

	for id, resident := range p.residents {
		if resident.committed {
			continue
		}
		state, ok := s.effects.ModelState(id)
		if ok && (state == process.StateStopped || state == process.StateShutdown) {
			delete(p.residents, id)
			if s.inFlight[id] == 0 {
				delete(p.logicalByPhysical, id)
			}
		} else if !ok || state != process.StateReady {
			p.unaccounted = true
		}
	}

	for id := range s.physicalRunningModels() {
		if _, known := p.residents[id]; known {
			continue
		}
		canonical := p.canonical(id)
		if canonical == "" {
			p.unaccounted = true
			continue
		}
		if _, ok := p.residents[canonical]; !ok {
			p.unaccounted = true
		}
	}
}

// placementSnapshot is an immutable view rebuilt from the injected GPU
// callback plus the scheduler's own resident accounting. The callback result
// is normalized to the frozen UUID order; ok is false when the inventory is
// invalid. Residents are keyed physically, so a logical ID can appear as one
// or two instances; each physical entry counts its vector exactly once.
func (s *FIFO) placementSnapshot() (Snapshot, bool) {
	p := s.placement
	gpus, ok := p.gpuSnapshot()
	if !ok {
		return Snapshot{}, false
	}
	snapshot := Snapshot{GPUs: gpus}
	actualByInstance := map[string]map[string]int64(nil)
	if p.cfg.InstanceMemory != nil {
		actualByInstance = p.cfg.InstanceMemory()
	}

	ids := make([]string, 0, len(p.residents))
	for id := range p.residents {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		resident := p.residents[id]
		state := resident.state
		if resident.committed {
			state = InstanceLoading
		}
		active := s.inFlight[resident.key]
		if state == InstanceReady && active >= s.limit(resident.logicalID) {
			state = InstanceSaturated
		}
		if resident.state == InstanceReady && !resident.committed {
			if model, ok := p.cfg.Models[resident.logicalID]; ok && model.Request.Split == nil {
				for gpuIndex, gpu := range gpus {
					if resident.vector[gpuIndex] <= 0 {
						continue
					}
					actual := actualByInstance[resident.key][gpu.UUID]
					if actual <= resident.vector[gpuIndex] {
						continue
					}
					resident.vector[gpuIndex] = actual
					key := learnedMemoryKey{signature: resident.signature, gpuUUID: gpu.UUID}
					if actual > p.learned[key] {
						p.learned[key] = actual
					}
				}
			}
		}
		snapshot.Instances = append(snapshot.Instances, Instance{
			Key:                 resident.key,
			LogicalID:           resident.logicalID,
			Signature:           resident.signature,
			State:               state,
			Vector:              append([]int64(nil), resident.vector...),
			Active:              active,
			ServiceTime:         resident.serviceTime,
			Demand:              p.modelDemand(resident.logicalID, p.cfg.Clock()),
			Protected:           resident.protected || resident.transitioning,
			ConfiguredProtected: resident.protected,
			Transitioning:       resident.transitioning,
			Committed:           resident.committed,
			Draining:            resident.draining,
			Opportunistic:       resident.key == ReplicaKey(resident.logicalID) && s.residentCount(resident.logicalID) > 1,
			LastActive:          resident.lastActive,
		})
	}
	for modelID, model := range p.cfg.Models {
		if model.Request.Split != nil {
			continue
		}
		model.Request.SingleByGPU = learnedDemandByGPU(p.learned, model.Request.Signature, gpus, model.Request.Single)
		p.cfg.Models[modelID] = model
	}
	return snapshot, true
}

func learnedDemandByGPU(learned map[learnedMemoryKey]int64, signature ProcessSignature, gpus []GPU, configured int64) []int64 {
	demands := make([]int64, len(gpus))
	for i, gpu := range gpus {
		demands[i] = configured
		if measured := learned[learnedMemoryKey{signature: signature, gpuUUID: gpu.UUID}]; measured > demands[i] {
			demands[i] = measured
		}
	}
	return demands
}

func (s *FIFO) recordPlacementDemand(modelID string, now time.Time) {
	p := s.placement
	p.demand[modelID] = p.modelDemand(modelID, now) + 1
	p.demandAt[modelID] = now
}

func (p *placementState) modelDemand(modelID string, now time.Time) float64 {
	demand := p.demand[modelID]
	at := p.demandAt[modelID]
	if demand <= 0 || at.IsZero() || !now.After(at) {
		return demand
	}
	return demand * math.Exp(-float64(now.Sub(at))/float64(placementDemandTau))
}

func (s *FIFO) placementWaitAge(req HandlerReq, now time.Time) time.Duration {
	if s.placement == nil || req.Respond == nil {
		return 0
	}
	arrival, ok := s.placement.arrivals[req.Respond]
	if !ok {
		return 0
	}
	age := now.Sub(arrival)
	if age < 0 {
		return 0
	}
	return age
}

// placementPlan computes the plan for canonical using the model's configured
// context. ok is false when the GPU inventory changed since EnablePlacement;
// callers must defer, not act.
func (s *FIFO) placementPlan(canonical string, now time.Time) (Decision, bool) {
	return s.placementPlanForContext(canonical, 0, now)
}

func (s *FIFO) OnPlacementInventoryChanged() {
	if s.placement == nil {
		return
	}
	offline := make(map[string]bool)
	for _, gpu := range s.placement.cfg.GPUs() {
		if gpu.Offline {
			offline[gpu.UUID] = true
		}
	}
	if len(offline) == 0 {
		s.drainQueuePlacement()
		return
	}
	affected := func(vector []int64) bool {
		for i, bytes := range vector {
			if bytes > 0 && i < len(s.placement.gpuOrder) && offline[s.placement.gpuOrder[i]] {
				return true
			}
		}
		return false
	}
	for id, swap := range maps.Clone(s.active) {
		if swap.placement == nil || !affected(swap.placement.Vector) {
			continue
		}
		swap.cancel()
		delete(s.active, id)
		logical := s.logicalForKey(id)
		for _, waiter := range swap.waiters {
			s.forgetPlacementDeadline(waiter)
			s.releaseContextTransition(waiter)
			s.release(logical)
			err := PlacementDecisionError{Model: logical, Reason: ReasonGPUOffline, Detail: "assigned GPU went offline while the model was loading"}
			s.updateManualRequest(waiter, "error", "", err.Error())
			s.effects.GrantError(waiter, err)
		}
		s.effects.StopProcesses(s.placement.stopTimeout(), []string{id})
		state, ok := s.effects.ModelState(id)
		if !ok || state == process.StateStopped || state == process.StateShutdown {
			delete(s.placement.residents, id)
		} else if resident := s.placement.residents[id]; resident != nil {
			resident.state, resident.committed, resident.protected = InstanceLoading, true, true
		}
	}
	for id, resident := range maps.Clone(s.placement.residents) {
		if !affected(resident.vector) {
			continue
		}
		s.effects.StopProcesses(s.placement.stopTimeout(), []string{id})
		state, ok := s.effects.ModelState(id)
		if !ok || state == process.StateStopped || state == process.StateShutdown {
			delete(s.placement.residents, id)
			continue
		}
		resident.state, resident.committed, resident.protected = InstanceLoading, true, true
	}
	s.drainQueuePlacement()
}

// placementPlanForContext computes the plan for canonical at the request's
// context, or the model's configured context when contextTokens is zero. ok is
// false when the GPU inventory changed since EnablePlacement; callers must
// defer, not act.
func (s *FIFO) placementPlanForContext(canonical string, contextTokens int, now time.Time) (Decision, bool) {
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return Decision{Action: ActionWait, Reason: ReasonInvalidInput, Detail: "GPU inventory changed since placement was enabled"}, false
	}
	model := s.placement.cfg.Models[canonical]
	request := model.Request
	request.LogicalID = canonical
	if contextTokens > 0 {
		request.Signature.Context = contextTokens
	}
	if request.Split == nil {
		request.SingleByGPU = learnedDemandByGPU(s.placement.learned, request.Signature, snapshot.GPUs, request.Single)
	}
	decision := s.planReplicasWithUnavailableGPUs(canonical, now, snapshot, request, model.MaxReplicas, s.plannerForPolicy(model.Policy))
	decision.Context = request.Signature.Context
	if decision.Action == ActionReject && s.maybeDrainReplicaFor(canonical, contextTokens, now) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Instance: canonical, Context: request.Signature.Context}, true
	}
	if decision.Action == ActionLoad && decision.Reason == ReasonDirectSingle && s.residentCount(canonical) > 0 &&
		!s.replicaAdmissionAllowed(canonical, s.placementQueueDemand(canonical, nil)) {
		return Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Instance: canonical, Context: request.Signature.Context}, true
	}
	return decision, true
}

// placementPlanForRequest preserves the request's retry constraints while
// recomputing against a fresh snapshot. A failed single-GPU load gets one
// alternate-GPU attempt; it cannot silently turn into a split or replica plan.
func (s *FIFO) placementPlanForRequest(req HandlerReq, canonical string, now time.Time) (Decision, bool) {
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return Decision{Action: ActionWait, Reason: ReasonInvalidInput, Detail: "GPU inventory changed since placement was enabled"}, false
	}
	return s.placementPlanForRequestSnapshot(req, canonical, now, snapshot)
}

func (s *FIFO) placementPlanForRequestSnapshot(req HandlerReq, canonical string, now time.Time, snapshot Snapshot) (Decision, bool) {
	return s.planPlacementRequestSnapshot(req, canonical, now, snapshot, true)
}

func (s *FIFO) plannerForPolicy(policy PlacementPolicy) PhysicalPlanner {
	planner := s.placement.planner
	if policy.Mode != "" && policy.Mode != "auto" {
		planner.EvictionPolicy = "lru"
	}
	return planner
}

func (s *FIFO) planReplicasWithUnavailableGPUs(modelID string, now time.Time, snapshot Snapshot, request Request, replicas int, planner PhysicalPlanner) Decision {
	filtered, offline, circuit := s.filteredPlacementSnapshot(modelID, snapshot)
	decision := planner.PlanReplicas(now, filtered, request, replicas)
	if decision.Action == ActionReject && decision.Reason == ReasonImpossible && hasSuspectGPU(snapshot) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Detail: "waiting for GPU health probe"}
	}
	return s.unavailableGPUReason(now, snapshot, decision, request, replicas, offline, circuit)
}

func hasSuspectGPU(snapshot Snapshot) bool {
	for _, gpu := range snapshot.GPUs {
		if gpu.Suspect {
			return true
		}
	}
	return false
}

func (s *FIFO) unavailableGPUReason(now time.Time, fullSnapshot Snapshot, decision Decision, request Request, replicas int, offline, circuit bool) Decision {
	if decision.Action != ActionReject || decision.Reason != ReasonImpossible || (!offline && !circuit) {
		return decision
	}
	originalSnapshot := cloneManualPlacementSnapshot(fullSnapshot)
	originalSnapshot.Instances = nil
	original := s.placement.planner.PlanReplicas(now, originalSnapshot, request, replicas)
	if original.Action == ActionReject {
		return decision
	}
	if offline {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Detail: "waiting for an unavailable GPU to recover"}
	} else {
		decision.Reason = ReasonCircuitOpen
		decision.Detail = "GPU placement has failed three consecutive starts; retry is blocked for 60 seconds"
	}
	return decision
}

func (s *FIFO) filteredPlacementSnapshot(modelID string, snapshot Snapshot) (Snapshot, bool, bool) {
	filtered := cloneManualPlacementSnapshot(snapshot)
	offline, circuit := false, false
	for i := range filtered.GPUs {
		gpu := &filtered.GPUs[i]
		blocked := gpu.Offline || gpu.Suspect
		if s.placement.cfg.GPUStartBlocked != nil && s.placement.cfg.GPUStartBlocked(modelID, gpu.UUID) {
			blocked, circuit = true, true
		}
		if !blocked {
			continue
		}
		if gpu.Offline {
			offline = true
		}
		gpu.Margin, gpu.External = gpu.Capacity, 0
	}
	if offline {
		for i := range filtered.Instances {
			for gpuIndex, bytes := range filtered.Instances[i].Vector {
				if bytes > 0 && gpuIndex < len(filtered.GPUs) && filtered.GPUs[gpuIndex].Offline {
					filtered.Instances[i].LogicalID = "__placement-offline-gpu__"
					break
				}
			}
		}
	}
	return filtered, offline, circuit
}

func (s *FIFO) planPlacementRequestSnapshot(req HandlerReq, canonical string, now time.Time, snapshot Snapshot, applyGuards bool) (Decision, bool) {
	model := s.placement.cfg.Models[canonical]
	request := model.Request
	request.LogicalID = canonical
	if req.ContextTokens > 0 {
		request.Signature.Context = req.ContextTokens
	}
	if request.Split == nil {
		request.SingleByGPU = learnedDemandByGPU(s.placement.learned, request.Signature, snapshot.GPUs, request.Single)
	}
	maxReplicas := model.MaxReplicas
	if req.placementRetries > 0 {
		request.Split = nil
		maxReplicas = 1
	}
	policy := model.Policy
	if req.PlacementMode != "" {
		policy = PlacementPolicy{Mode: req.PlacementMode, GPUs: append([]string(nil), req.GPUUUIDs...)}
		if policy.Mode != "force" {
			maxReplicas = 1
		}
	}
	snapshot.WaitAge = s.placementWaitAge(req, now)
	planner := s.plannerForPolicy(policy)
	if policy.Mode == "force" || policy.Mode == "split" {
		for _, uuid := range policy.GPUs {
			for _, gpu := range snapshot.GPUs {
				if gpu.UUID != uuid {
					continue
				}
				if gpu.Offline {
					return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Detail: "forced GPU " + uuid + " is unavailable; waiting for recovery"}, false
				}
				if gpu.Suspect {
					return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Detail: "forced GPU " + uuid + " is being probed"}, false
				}
				if s.placement.cfg.GPUStartBlocked != nil && s.placement.cfg.GPUStartBlocked(canonical, uuid) {
					return Decision{Action: ActionReject, Reason: ReasonCircuitOpen, Detail: "GPU " + uuid + " is blocked for 60 seconds after repeated start failures"}, true
				}
			}
		}
	}
	fullSnapshot := snapshot
	snapshot, _, _ = s.filteredPlacementSnapshot(canonical, snapshot)
	for i := range snapshot.Instances {
		instance := &snapshot.Instances[i]
		if instance.LogicalID == canonical && instance.Signature != request.Signature {
			instance.LogicalID = "__placement-incompatible-context__"
			instance.Signature = ProcessSignature{Weights: "placement-incompatible-context"}
			instance.Protected = true
		}
	}
	preferredGPU := ""
	switch policy.Mode {
	case "", "auto":
	case "prefer":
		if len(policy.GPUs) != 1 || !snapshotHasGPU(snapshot, policy.GPUs[0]) {
			return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "preferred GPU UUID is not configured"}, true
		}
		preferredGPU = policy.GPUs[0]
	case "force":
		if len(policy.GPUs) != 1 || !snapshotHasGPU(snapshot, policy.GPUs[0]) {
			return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "forced GPU UUID is not configured"}, true
		}
		restrictSnapshotForRequest(snapshot, policy.GPUs, canonical)
	case "split":
		if len(policy.GPUs) < 2 || !placementVectorWithin(snapshot, request.Split, policy.GPUs) {
			return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "split policy requires a compatible configured split vector and GPU set"}, true
		}
		request.Single = 0
		restrictSnapshotForRequest(snapshot, policy.GPUs, canonical)
	case "instance":
		if len(policy.GPUs) != 1 {
			return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "instance policy requires one physical instance ID"}, true
		}
		resident := s.placement.residents[policy.GPUs[0]]
		if resident == nil || resident.logicalID != canonical || resident.signature != request.Signature {
			return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "requested instance is not a compatible resident"}, true
		}
		if !instanceHasAvailableGPUs(snapshot, Instance{Vector: resident.vector}) {
			return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Instance: resident.key, Detail: "instance GPU is unavailable"}, true
		}
		if resident.draining {
			return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Instance: resident.key, Detail: "instance is draining"}, true
		}
		if resident.committed || resident.state == InstanceLoading || s.inFlight[resident.key] >= s.limit(canonical) {
			return Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Instance: resident.key}, true
		}
		return Decision{Action: ActionReuse, Reason: ReasonCompatibleReady, Instance: resident.key, Context: request.Signature.Context}, true
	default:
		return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "unknown placement policy"}, true
	}
	if req.placementExcludedGPU != "" {
		used, _ := placementResources(snapshot)
		found := false
		for i := range snapshot.GPUs {
			gpu := &snapshot.GPUs[i]
			if gpu.UUID != req.placementExcludedGPU {
				continue
			}
			found = true
			// Model the failed device as fully occupied by its accounted
			// residents/reservations. Protect those instances in this planning
			// snapshot so an eviction plan cannot select the failed GPU again.
			// This is an immutable planning view; the live budget is untouched.
			gpu.Capacity = addClamp(gpu.Margin, used[i])
			if gpu.Capacity == 0 {
				gpu.Capacity = 1
				gpu.Margin = 1
			}
			gpu.External = 0
			for j := range snapshot.Instances {
				if snapshot.Instances[j].Vector[i] > 0 {
					snapshot.Instances[j].Protected = true
				}
			}
			break
		}
		if !found {
			return Decision{Action: ActionWait, Reason: ReasonInvalidInput, Detail: "failed GPU is no longer in the configured inventory"}, false
		}
	}
	decision := planner.PlanReplicas(now, snapshot, request, maxReplicas)
	if decision.Action == ActionReject && decision.Reason == ReasonImpossible && hasSuspectGPU(fullSnapshot) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Detail: "waiting for GPU health probe"}, false
	}
	_, offline, circuit := s.filteredPlacementSnapshot(canonical, fullSnapshot)
	decision = s.unavailableGPUReason(now, fullSnapshot, decision, request, maxReplicas, offline, circuit)
	decision.Context = request.Signature.Context
	if preferredGPU != "" {
		if decision.Action == ActionReuse || (decision.Action == ActionWait && (decision.Reason == ReasonCompatibleCommitted || decision.Reason == ReasonCompatibleLoading || decision.Reason == ReasonCompatibleSaturated)) {
			// Keep an already compatible instance; a soft preference does not migrate it.
		} else {
			directRequest := request
			directRequest.Split = nil
			preferredSnapshot := cloneManualPlacementSnapshot(snapshot)
			restrictSnapshotToGPUs(preferredSnapshot, []string{preferredGPU})
			preferred := planner.Plan(now, preferredSnapshot, directRequest)
			preferred.Context = request.Signature.Context
			preferredDirect := preferred.Action == ActionLoad && preferred.Reason == ReasonDirectSingle &&
				len(preferred.GPUs) == 1 && preferred.GPUs[0] == preferredGPU
			if preferredDirect {
				decision = preferred
			} else {
				fallback := planner.Plan(now, snapshot, directRequest)
				fallback.Context = request.Signature.Context
				fallbackDirect := fallback.Action == ActionLoad && fallback.Reason == ReasonDirectSingle &&
					len(fallback.GPUs) == 1 && fallback.GPUs[0] != preferredGPU
				if fallbackDirect {
					fallback.Detail = "preferred GPU " + preferredGPU + " unavailable; fell back to GPU " + fallback.GPUs[0]
					decision = fallback
				} else if preferred.Action == ActionLoad && preferred.Reason == ReasonEvictSingle &&
					len(preferred.GPUs) == 1 && preferred.GPUs[0] == preferredGPU {
					// Prefer every allocation that fits without eviction, then evict
					// on the preferred GPU before considering a fallback eviction.
					decision = preferred
				} else if fallback.Action == ActionLoad && fallback.Reason == ReasonEvictSingle &&
					len(fallback.GPUs) == 1 && fallback.GPUs[0] != preferredGPU {
					decision = fallback
				}
			}
		}
	}
	if applyGuards && decision.Action == ActionLoad && s.residentCount(canonical) > 0 && !s.validReplicaLoad(req, canonical, decision, snapshot) {
		if replica, ok := s.directReplicaOnEmptyGPU(req, canonical, request, policy, snapshot); ok {
			decision = replica
		} else {
			decision = Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Instance: canonical, Context: request.Signature.Context, Detail: "another instance may load only as an eligible replica on a distinct empty GPU"}
		}
	}
	if applyGuards && decision.Action == ActionReject && decision.Reason == ReasonImpossible {
		if temporaryCapacityWouldFreePlacement(s.placement.planner, now, snapshot, request) {
			decision = Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Detail: "placement capacity is temporarily occupied"}
		}
	}
	if applyGuards && decision.Action == ActionReject && s.maybeDrainReplicaFor(canonical, request.Signature.Context, now) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Instance: canonical, Context: request.Signature.Context}, true
	}
	if applyGuards && decision.Action == ActionLoad && decision.Reason == ReasonDirectSingle && s.residentCount(canonical) > 0 &&
		!s.replicaAdmissionAllowed(canonical, s.placementQueueDemand(canonical, &req)) {
		return Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Instance: canonical, Context: request.Signature.Context}, true
	}
	return decision, true
}

func (s *FIFO) directReplicaOnEmptyGPU(req HandlerReq, canonical string, request Request, policy PlacementPolicy, snapshot Snapshot) (Decision, bool) {
	model := s.placement.cfg.Models[canonical]
	if model.MaxReplicas != 2 || req.placementRetries > 0 || request.Single <= 0 || policy.Mode == "split" || policy.Mode == "instance" ||
		s.residentCount(canonical) != 1 || !s.replicaAdmissionAllowed(canonical, s.placementQueueDemand(canonical, &req)) {
		return Decision{}, false
	}
	_, available := placementResources(snapshot)
	order := gpuOrder(snapshot)
	if policy.Mode == "force" {
		if len(policy.GPUs) != 1 {
			return Decision{}, false
		}
		order = nil
		for i, gpu := range snapshot.GPUs {
			if gpu.UUID == policy.GPUs[0] {
				order = []int{i}
				break
			}
		}
		if len(order) == 0 {
			return Decision{}, false
		}
	} else if policy.Mode == "prefer" {
		if len(policy.GPUs) != 1 {
			return Decision{}, false
		}
		preferred := -1
		for i, gpu := range snapshot.GPUs {
			if gpu.UUID == policy.GPUs[0] {
				preferred = i
				break
			}
		}
		if preferred < 0 {
			return Decision{}, false
		}
		order = append([]int{preferred}, order...)
	}
	seen := make(map[int]bool, len(order))
	for _, gi := range order {
		if gi < 0 || gi >= len(snapshot.GPUs) || seen[gi] {
			continue
		}
		seen[gi] = true
		if gpuActive(snapshot, gi) || available[gi] < request.singleForGPU(gi) || gpuHasResidentOrReservation(snapshot, gi) {
			continue
		}
		vector := make([]int64, len(snapshot.GPUs))
		vector[gi] = request.singleForGPU(gi)
		decision := loadDecision(snapshot, vector, []int{gi}, nil, nil, ReasonDirectSingle)
		decision.Context = request.Signature.Context
		if s.validReplicaLoad(req, canonical, decision, snapshot) {
			return decision, true
		}
	}
	return Decision{}, false
}

func (s *FIFO) validReplicaLoad(req HandlerReq, canonical string, decision Decision, snapshot Snapshot) bool {
	model := s.placement.cfg.Models[canonical]
	if _, moving := s.placement.moves[canonical]; moving {
		return s.residentCount(canonical) == 0
	}
	if model.MaxReplicas != 2 || req.placementRetries > 0 || (req.PlacementMode != "" && req.PlacementMode != "force") || model.Request.Single <= 0 ||
		decision.Reason != ReasonDirectSingle || positiveVectorEntries(decision.Vector) != 1 || len(decision.GPUs) != 1 ||
		!s.replicaAdmissionAllowed(canonical, s.placementQueueDemand(canonical, &req)) {
		return false
	}
	if s.residentCount(canonical) != 1 {
		return false
	}
	_, available := placementResources(snapshot)
	for i, bytes := range decision.Vector {
		if bytes <= 0 {
			continue
		}
		if i >= len(snapshot.GPUs) || available[i] < bytes || gpuActive(snapshot, i) || gpuHasResidentOrReservation(snapshot, i) {
			return false
		}
	}
	return true
}

func cloneManualPlacementSnapshot(snapshot Snapshot) Snapshot {
	clone := snapshot
	clone.GPUs = append([]GPU(nil), snapshot.GPUs...)
	clone.Instances = append([]Instance(nil), snapshot.Instances...)
	for i := range clone.Instances {
		clone.Instances[i].Vector = append([]int64(nil), snapshot.Instances[i].Vector...)
	}
	clone.Reservations = append([]Reservation(nil), snapshot.Reservations...)
	for i := range clone.Reservations {
		clone.Reservations[i].Vector = append([]int64(nil), snapshot.Reservations[i].Vector...)
	}
	return clone
}

func temporaryCapacityWouldFreePlacement(planner PhysicalPlanner, now time.Time, snapshot Snapshot, request Request) bool {
	simulated := cloneManualPlacementSnapshot(snapshot)
	kept := simulated.Instances[:0]
	for _, instance := range simulated.Instances {
		configuredProtected := instance.ConfiguredProtected || (instance.Protected && !instance.Transitioning)
		if configuredProtected {
			kept = append(kept, instance)
		}
	}
	simulated.Instances = kept
	decision := planner.Plan(now, simulated, request)
	return decision.Action != ActionReject
}

func snapshotHasGPU(snapshot Snapshot, uuid string) bool {
	for _, gpu := range snapshot.GPUs {
		if gpu.UUID == uuid {
			return true
		}
	}
	return false
}

func restrictSnapshotToGPUs(snapshot Snapshot, allowed []string) {
	keep := make(map[string]bool, len(allowed))
	for _, uuid := range allowed {
		keep[uuid] = true
	}
	used, _ := placementResources(snapshot)
	for i := range snapshot.GPUs {
		if keep[snapshot.GPUs[i].UUID] {
			continue
		}
		gpu := &snapshot.GPUs[i]
		gpu.Capacity = addClamp(gpu.Margin, addClamp(gpu.External, used[i]))
		if gpu.Capacity == 0 {
			// Preserve a valid snapshot while leaving no allocatable bytes on
			// GPUs outside a force target.
			gpu.Capacity = 1
		}
	}
	for i := range snapshot.Instances {
		outside, overlapsTarget := false, false
		for gi, bytes := range snapshot.Instances[i].Vector {
			if bytes == 0 {
				continue
			}
			if keep[snapshot.GPUs[gi].UUID] {
				overlapsTarget = true
			} else {
				outside = true
			}
		}
		if outside {
			// Keep the full vector and active count for accounting. A force target
			// may evict a cross-GPU resident that occupies the requested GPU, but
			// must never evict a resident that uses only unrelated GPUs.
			if !overlapsTarget {
				snapshot.Instances[i].Protected = true
			}
			snapshot.Instances[i].LogicalID = "__manual-placement-outside-target__"
			snapshot.Instances[i].Signature = ProcessSignature{Weights: "manual-placement-outside-target"}
		}
	}
}

func restrictSnapshotForRequest(snapshot Snapshot, allowed []string, logical string) {
	keep := make(map[string]bool, len(allowed))
	for _, uuid := range allowed {
		keep[uuid] = true
	}
	for i := range snapshot.Instances {
		instance := &snapshot.Instances[i]
		if instance.LogicalID != logical {
			continue
		}
		for gi, bytes := range instance.Vector {
			if bytes > 0 && !keep[snapshot.GPUs[gi].UUID] {
				// A request override is not an implicit model move. Keep the
				// current logical instance protected while excluding it from reuse.
				instance.Protected = true
				break
			}
		}
	}
	restrictSnapshotToGPUs(snapshot, allowed)
}

func placementVectorMatchesGPUSet(snapshot Snapshot, vector []int64, allowed []string) bool {
	if !placementVectorWithin(snapshot, vector, allowed) {
		return false
	}
	selected := make(map[string]bool, len(allowed))
	for _, gpu := range allowed {
		selected[gpu] = true
	}
	for i, bytes := range vector {
		if (bytes > 0) != selected[snapshot.GPUs[i].UUID] {
			return false
		}
	}
	return true
}

func placementVectorWithin(snapshot Snapshot, vector []int64, allowed []string) bool {
	if len(vector) != len(snapshot.GPUs) {
		return false
	}
	keep := make(map[string]bool, len(allowed))
	for _, uuid := range allowed {
		if !snapshotHasGPU(snapshot, uuid) || keep[uuid] {
			return false
		}
		keep[uuid] = true
	}
	used := 0
	for i, bytes := range vector {
		if bytes > 0 {
			used++
			if !keep[snapshot.GPUs[i].UUID] {
				return false
			}
		}
	}
	return used >= 2
}

func (s *FIFO) placementQueueDemand(canonical string, current *HandlerReq) int {
	queued := 0
	currentQueued := false
	for _, req := range s.queued {
		if s.placement.canonical(req.Model) != canonical {
			continue
		}
		queued++
		if current != nil && req.Respond == current.Respond {
			currentQueued = true
		}
	}
	if !currentQueued {
		queued++
	}
	return queued
}

func (s *FIFO) maybeDrainReplicaFor(target string, contextTokens int, now time.Time) bool {
	p := s.placement
	if p == nil || target == "" {
		return false
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return false
	}
	request := p.cfg.Models[target].Request
	request.LogicalID = target
	if contextTokens > 0 {
		request.Signature.Context = contextTokens
	}
	// Capacity that is only occupied by running, unprotected instances may
	// become available after graceful drains. Test that future plan without
	// changing live accounting or treating protected residents as disposable.
	simulated := snapshot
	simulated.Instances = append([]Instance(nil), snapshot.Instances...)
	for i := range simulated.Instances {
		if !simulated.Instances[i].Protected {
			simulated.Instances[i].Active = 0
			simulated.Instances[i].Committed = false
			simulated.Instances[i].State = InstanceReady
		}
	}
	marked := false
	for _, inst := range snapshot.Instances {
		if !strings.HasSuffix(inst.Key, replicaKeySuffix) || inst.LogicalID == target || inst.Draining || inst.Protected {
			continue
		}
		if _, primary := p.residents[inst.LogicalID]; !primary {
			continue
		}
		decision := p.planner.Plan(now, simulated, request)
		victim := false
		for _, planned := range decision.Victims {
			if planned.Instance == inst.Key {
				victim = true
				break
			}
		}
		if decision.Action != ActionLoad || !victim {
			continue
		}
		if p.claim != nil && p.claim.canonical != target {
			for i, bytes := range inst.Vector {
				if bytes > 0 && p.claim.need[snapshot.GPUs[i].UUID] > 0 {
					victim = false
					break
				}
			}
			if !victim {
				continue
			}
		}
		resident := p.residents[inst.Key]
		if resident != nil {
			resident.draining = true
			resident.drainFor = target
			marked = true
		}
	}
	return marked
}

func (s *FIFO) reconcileReplicaDrains(now time.Time) bool {
	p := s.placement
	if p == nil {
		return false
	}
	changed := false
	queuedTarget := func(target string) bool {
		if _, moving := p.moves[target]; moving {
			return true
		}
		for _, req := range s.queued {
			if p.canonical(req.Model) == target && !reqCancelled(req) {
				return true
			}
		}
		return false
	}
	for key, resident := range p.residents {
		if !resident.draining {
			continue
		}
		if !queuedTarget(resident.drainFor) {
			resident.draining = false
			resident.drainFor = ""
			resident.drainRetry = time.Time{}
			continue
		}
		// A committed load owns this physical allocation even when it has not
		// granted any inference slots yet. Keep its resident and VRAM accounted
		// until SwapDone has delivered its assigned waiters.
		if s.inFlight[key] != 0 || s.active[key] != nil {
			continue
		}
		if resident.drainRetry.After(now) {
			continue
		}
		if p.claim != nil && p.claim.canonical != resident.drainFor {
			reserved := false
			for i, bytes := range resident.vector {
				if bytes > 0 && i < len(p.gpuOrder) && p.claim.need[p.gpuOrder[i]] > 0 {
					reserved = true
					break
				}
			}
			if reserved {
				continue
			}
		}
		resident.drainRetry = time.Time{}
		p.effects.StopProcesses(p.stopTimeout(), []string{key})
		state, known := p.effects.ModelState(key)
		if !known || !stoppedProcess(state) {
			resident.drainRetry = now.Add(time.Second)
			continue
		}
		delete(p.residents, key)
		delete(p.logicalByPhysical, key)
		for requestID, start := range p.serviceStarts {
			if start.physical == key {
				delete(p.serviceStarts, requestID)
			}
		}
		changed = true
	}
	return changed
}

func (s *FIFO) startPendingMoves(now time.Time) {
	p := s.placement
	for model, policy := range p.moves {
		stillResident := false
		loadingSource := false
		for _, resident := range p.residents {
			if resident.logicalID == model {
				stillResident = true
				if resident.committed || resident.state == InstanceLoading {
					loadingSource = true
				}
			}
		}
		if loadingSource {
			continue
		}
		impact, err := s.PreviewPlacementMove(model, policy.GPUs)
		if err != nil || impact["claimBlocked"] == true || impact["planAction"] != ActionLoad {
			continue
		}
		if stillResident {
			for _, resident := range p.residents {
				if resident.logicalID == model {
					resident.draining, resident.drainFor = true, model
				}
			}
			if s.reconcileReplicaDrains(now) {
				s.startPendingMoves(now)
			}
			continue
		}
		req := HandlerReq{Model: model, PlacementMode: policy.Mode, GPUUUIDs: append([]string(nil), policy.GPUs...)}
		decision, ok := s.placementPlanForRequest(req, model, now)
		if !ok || decision.Action != ActionLoad {
			// No unsafe speculative swap: retain the move as pending until a new
			// inventory or capacity event makes a direct target load possible.
			continue
		}
		if p.claim != nil && p.claim.canonical != model {
			blocked := false
			for _, uuid := range decision.GPUs {
				if p.claim.need[uuid] > 0 {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
		}
		if len(decision.Victims) > 0 {
			for _, victim := range decision.Victims {
				resident := p.residents[victim.Instance]
				if resident == nil || resident.protected || resident.committed || s.inFlight[victim.Instance] > 0 {
					continue
				}
				resident.draining, resident.drainFor = true, model
			}
			if s.reconcileReplicaDrains(now) {
				s.startPendingMoves(now)
			}
			continue
		}
		s.startPlacementLoadWaiters(nil, model, model, decision, now)
	}
}

// replicaAdmissionAllowed compares measured queue/service ETA against a cold
// replica's load plus service ETA. With no trustworthy samples it stays
// conservative unless the operator explicitly enables the queue threshold.
func (s *FIFO) replicaAdmissionAllowed(canonical string, queued int) bool {
	model := s.placement.cfg.Models[canonical]
	if model.MaxReplicas < 2 {
		return false
	}
	timing := s.placement.timings[canonical]
	if timing.loads > 0 && timing.services > 0 && timing.load > 0 && timing.service > 0 {
		active := 0
		for key, resident := range s.placement.residents {
			if resident.logicalID == canonical {
				active += s.inFlight[key]
			}
		}
		estimator := s.placement.cfg.EstimateReplicaETA
		if estimator == nil {
			estimator = ReplicaETA
		}
		primaryETA, replicaETA, ok := estimator(active, queued, s.limit(canonical), timing.load, timing.service)
		if !ok {
			return false
		}
		savings := primaryETA - replicaETA
		return savings > model.ReplicaMinSavings
	}
	return model.ReplicaQueueThreshold > 0 && queued >= model.ReplicaQueueThreshold
}

// placementVictimizes reports whether an already committed plan would stop the
// resident a reuse decision wants to serve. No live request may be granted to
// a victim of another load.
func (s *FIFO) placementVictimizes(instanceKey string) bool {
	if instanceKey == "" {
		return false
	}
	if s.placement.stoppingVictims[instanceKey] {
		return true
	}
	for _, sw := range s.active {
		if sw.placement == nil {
			continue
		}
		for _, victim := range sw.placement.Victims {
			if victim.Instance == instanceKey {
				return true
			}
		}
	}
	return false
}

// admitCanonical is the placement equivalent of admit, keyed by canonical ID
// so aliases share one logical admission cap. The cap covers every permitted
// copy; per-process limits are enforced when a request is granted.
func (s *FIFO) admitCanonical(req HandlerReq, canonical string) bool {
	if s.reserved[canonical] >= s.logicalLimit(canonical) {
		s.rejectAdmission(req, swaputil.ConcurrencyLimitError{})
		return false
	}
	if !sendAdmission(req, nil) {
		return false
	}
	s.reserved[canonical]++
	return true
}

// logicalLimit is the admission cap for a logical ID: the configured
// per-process concurrency limit times the number of permitted copies, plus
// the per-model queue allowance. The multiplication is clamped so a doubled
// limit cannot overflow.
func (s *FIFO) logicalLimit(canonical string) int {
	limit := s.limit(canonical)
	replicas := s.replicaCopies(canonical)
	maxQueued := s.placement.cfg.MaxQueuedRequestsPerModel
	if limit > math.MaxInt/replicas {
		return math.MaxInt
	}
	totalActive := limit * replicas
	if maxQueued > math.MaxInt-totalActive {
		return math.MaxInt
	}
	return totalActive + maxQueued
}

// replicaCopies is the number of process copies permitted for a logical ID.
func (s *FIFO) replicaCopies(canonical string) int {
	if s.placement != nil && s.placement.cfg.Models[canonical].MaxReplicas >= 2 {
		return 2
	}
	return 1
}

// residentCount counts the scheduler's resident entries for a logical ID.
func (s *FIFO) residentCount(canonical string) int {
	count := 0
	for _, resident := range s.placement.residents {
		if resident.logicalID == canonical {
			count++
		}
	}
	return count
}

// replicaKeyForLoad picks the physical key of a new load: the primary while it
// is free, otherwise the private replica key. It returns "" when every
// permitted copy already has a resident.
func (s *FIFO) replicaKeyForLoad(canonical string) string {
	if s.residentCount(canonical) >= s.replicaCopies(canonical) {
		return ""
	}
	if _, occupied := s.placement.residents[canonical]; !occupied {
		return canonical
	}
	return ReplicaKey(canonical)
}

// placementLoadFor returns an in-flight placement load for a logical ID,
// preferring preferred when it names one. Primary is checked before secondary.
func (s *FIFO) placementLoadFor(canonical, preferred string) (*activeSwap, string) {
	keys := []string{canonical}
	if s.replicaCopies(canonical) == 2 {
		keys = append(keys, ReplicaKey(canonical))
	}
	if preferred != "" {
		keys = append([]string{preferred}, keys...)
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		if sw, ok := s.active[key]; ok && sw.placement != nil {
			if resident := s.placement.residents[key]; resident != nil && resident.draining {
				continue
			}
			return sw, key
		}
	}
	return nil, ""
}

// canJoinPlacementLoad reports whether one more waiter can still be granted by
// this physical instance without exceeding its per-process limit.
func (s *FIFO) canJoinPlacementLoad(sw *activeSwap, physical, canonical string) bool {
	return s.inFlight[physical]+len(sw.waiters) < s.limit(canonical)
}

func (s *FIFO) requestCanJoinLoad(req HandlerReq, sw *activeSwap, physical, canonical string) bool {
	if sw == nil || sw.placement == nil {
		return false
	}
	return s.requestCanUsePlacement(req, canonical, physical, sw.placement.Vector)
}

func (s *FIFO) requestCanUsePlacement(req HandlerReq, canonical, physical string, vector []int64) bool {
	policy := s.placement.cfg.Models[canonical].Policy
	if req.PlacementMode != "" {
		policy = PlacementPolicy{Mode: req.PlacementMode, GPUs: req.GPUUUIDs}
	}
	if policy.Mode == "" || policy.Mode == "auto" || policy.Mode == "prefer" {
		return true
	}
	switch policy.Mode {
	case "instance":
		return len(policy.GPUs) == 1 && policy.GPUs[0] == physical
	case "force":
		if len(policy.GPUs) != 1 || len(vector) != len(s.placement.gpuOrder) {
			return false
		}
		for i, bytes := range vector {
			if bytes > 0 && s.placement.gpuOrder[i] != policy.GPUs[0] {
				return false
			}
		}
		return positiveVectorEntries(vector) == 1
	case "split":
		if len(vector) != len(s.placement.gpuOrder) {
			return false
		}
		for i, bytes := range vector {
			if bytes > 0 && !slices.Contains(policy.GPUs, s.placement.gpuOrder[i]) {
				return false
			}
		}
		return positiveVectorEntries(vector) >= 2
	default:
		return false
	}
}

// logicalForKey resolves a physical key to its canonical logical ID. The map is
// kept past resident removal while served requests are still in flight.
func (s *FIFO) logicalForKey(physical string) string {
	p := s.placement
	if logical, ok := p.logicalByPhysical[physical]; ok {
		return logical
	}
	if resident := p.residents[physical]; resident != nil && resident.logicalID != "" {
		return resident.logicalID
	}
	if canonical := p.canonical(physical); canonical != "" {
		return canonical
	}
	return physical
}

// grantPhysical hands req to one physical instance. The reservation is keyed by
// the logical ID; in-flight accounting is per process so each replica observes
// its own concurrency limit. The original HandlerReq reaches GrantServe
// unchanged, preserving alias context and response channel.
func (s *FIFO) grantPhysical(req HandlerReq, physical, canonical string) {
	if s.expiredPlacementWaiter(req, s.placement.cfg.Clock()) {
		return
	}
	if reqCancelled(req) {
		s.logger.Debugf("%s: dropping cancelled request for %s before grant", s.name, canonical)
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		return
	}
	if err := swaputil.SetReqData(req.Ctx, "fifo_priority", strconv.Itoa(s.cfg.Priority[canonical])); err != nil {
		s.logger.Debugf("failed to set fifo_priority metadata: %v", err)
	}
	if s.effects.GrantServe(req, physical) {
		s.inFlight[physical]++
		if req.Inference {
			s.placement.serviceStarts[req.RequestID] = placementServiceStart{physical: physical, at: s.placement.cfg.Clock()}
		}
		s.placement.logicalByPhysical[physical] = canonical
		s.updateManualRequest(req, "active", physical, "dispatched")
	} else {
		s.release(canonical)
		s.updateManualRequest(req, "cancelled", "", "client disconnected before dispatch")
	}
	s.forgetPlacementDeadline(req)
}

// drainQueuePlacement recomputes every plan against a fresh snapshot instead
// of trusting the one that queued the request. Serialization is preserved:
// loads started early in the drain are visible to later requests.
func (s *FIFO) drainQueuePlacement() {
	p := s.placement
	s.syncPlacementClaim()
	if len(s.queued) == 0 {
		p.placementRetryAt = time.Time{}
		now := s.placement.cfg.Clock()
		s.reconcileReplicaDrains(now)
		s.startPendingMoves(now)
		return
	}
	now := s.placement.cfg.Clock()
	s.reconcileResidents(now)

	pending := append([]HandlerReq(nil), s.queued...)
	var remaining []HandlerReq
	transitionBarrier := make(map[string]bool)
	transitionOwners := make(map[string]HandlerReq)
	for _, req := range pending {
		canonical := s.placement.canonical(req.Model)
		if canonical == "" || reqCancelled(req) {
			continue
		}
		if deadline, ok := s.placementDeadlineFor(req); ok && !now.Before(deadline.at) {
			continue
		}
		if len(s.incompatiblePlacementResidents(req, canonical)) == 0 {
			continue
		}
		if _, hasOwner := transitionOwners[canonical]; !hasOwner {
			transitionOwners[canonical] = req
		}
	}
	for canonical, owner := range transitionOwners {
		if transition, ok := s.placement.contextTransitions[canonical]; ok && transition.respond != owner.Respond {
			transition.respond = owner.Respond
			s.placement.contextTransitions[canonical] = transition
		}
	}
	drained := s.reconcileReplicaDrains(now)
	queueChanged := false
	for index, req := range pending {
		// A blocked request leaves the logical queue unchanged. Rebuild the live
		// view only after a request leaves it, avoiding a full suffix copy for
		// every waiter in a blocked pass.
		if queueChanged {
			s.queued = append(append(s.queued[:0], remaining...), pending[index:]...)
			drained = s.reconcileReplicaDrains(now) || drained
			s.syncPlacementClaim()
			s.ensurePlacementClaim(now)
			queueChanged = false
		}
		canonical := s.placement.canonical(req.Model)
		// A delayed OnCancel must not let a dead caller be admitted from the
		// queue or start a load. Release its slot exactly once here.
		if reqCancelled(req) {
			s.logger.Debugf("%s: dropping cancelled queued request for %s", s.name, req.Model)
			s.forgetPlacementDeadline(req)
			s.releasePlacementClaim(req)
			s.releaseContextTransition(req)
			if canonical != "" {
				s.release(canonical)
			}
			s.updateManualRequest(req, "cancelled", "", "client cancelled while queued")
			queueChanged = true
			continue
		}
		if s.expiredPlacementWaiter(req, now) {
			s.releasePlacementClaim(req)
			s.releaseContextTransition(req)
			queueChanged = true
			continue
		}
		if s.placement.pendingEvictions[req.Respond] {
			remaining = append(remaining, req)
			continue
		}
		if canonical == "" {
			s.forgetPlacementDeadline(req)
			s.releasePlacementClaim(req)
			s.grantError(req, ErrModelNotFound)
			queueChanged = true
			continue
		}
		if transitionBarrier[canonical] {
			remaining = append(remaining, req)
			continue
		}
		// A confirmed move is an operator-controlled drain/reload transaction.
		// New inference for this logical model waits until the replacement is
		// ready instead of being served by a fallback placement mid-move.
		if _, moving := s.placement.moves[canonical]; moving {
			remaining = append(remaining, req)
			continue
		}
		if s.placement.unaccounted {
			s.armPlacementRetry(now)
			remaining = append(remaining, req)
			continue
		}
		transition, transitioning := s.placement.contextTransitions[canonical]
		ownsTransition := transitioning && transition.respond == req.Respond
		needsTransition := len(s.incompatiblePlacementResidents(req, canonical)) > 0
		if wait, handled := s.prepareContextTransition(req, canonical, now); handled {
			if wait {
				remaining = append(remaining, req)
				transitionBarrier[canonical] = true
			} else {
				queueChanged = true
			}
			continue
		}
		decision, inventoryOK := s.placementPlanForRequest(req, canonical, now)
		if req.RequestID != "" {
			destination := strings.Join(decision.GPUs, ",")
			if decision.Action == ActionReuse {
				destination = decision.Instance
			}
			s.updateManualRequest(req, "pending", destination, string(decision.Reason)+": "+decision.Detail)
		}
		if !inventoryOK {
			s.armPlacementRetry(now)
			remaining = append(remaining, req)
			continue
		}
		if s.placementClaimOwns(req) {
			s.refreshPlacementClaim(req, decision)
		}
		// Once an older request remains queued, a later request must not jump
		// ahead of it by starting a replica.
		if s.resolvePlacement(req, canonical, decision, now, len(remaining) == 0) {
			remaining = append(remaining, req)
		} else {
			s.releasePlacementClaim(req)
			s.releaseContextTransition(req)
			queueChanged = true
		}
		if ownsTransition || (needsTransition && decision.Action != ActionReject) {
			transitionBarrier[canonical] = true
		}
	}
	s.queued = remaining
	if len(remaining) == 0 {
		s.placement.placementRetryAt = time.Time{}
	}
	broadcastQueuePositions(s.queued)
	s.ensurePlacementClaim(now)
	drained = s.reconcileReplicaDrains(now) || drained
	s.startPendingMoves(now)
	if drained {
		s.drainQueuePlacement()
	}
}

// onSwapDonePlacement fans a matching generation out to its waiters, then
// reconciles the resident and recomputes the queue. A stale generation is
// ignored so a late result cannot release a newer load's capacity.
//
// Only a confirmed StateReady serves waiters. Any other outcome (load error,
// unknown state, stopping, stopped, shutdown or otherwise not ready) resolves
// every waiter with a controlled error and releases its reservation exactly
// once; nothing is re-enqueued. The resident's vector stays accounted while the
// process is stopping or its state is unknown, because VRAM is not confirmed
// freed until the process reports stopped or shut down.
func (s *FIFO) onSwapDonePlacement(ev SwapDone) {
	sw, ok := s.active[ev.ModelID]
	if !ok || sw.generation != ev.Generation || sw.placement == nil {
		return
	}
	sw.cancel()
	delete(s.active, ev.ModelID)
	logical := s.logicalForKey(ev.ModelID)

	now := s.placement.cfg.Clock()
	state, stateOK := s.effects.ModelState(ev.ModelID)
	_, inventoryOK := s.placement.gpuSnapshot()
	processReady := stateOK && state == process.StateReady
	ready := ev.Err == nil && processReady && inventoryOK
	confirmedStopped := stateOK && (state == process.StateStopped || state == process.StateShutdown)
	if policy, moving := s.placement.moves[logical]; moving && placementDecisionMatchesMove(s.placement, policy, sw.placement) {
		delete(s.placement.moves, logical)
		if !ready {
			if resident := s.placement.residents[ev.ModelID]; resident != nil {
				resident.draining = false
				resident.drainFor = ""
			}
		}
	}

	if resident := s.placement.residents[ev.ModelID]; resident != nil {
		switch {
		case confirmedStopped:
			delete(s.placement.residents, ev.ModelID)
			if s.inFlight[ev.ModelID] == 0 {
				delete(s.placement.logicalByPhysical, ev.ModelID)
			}
		case processReady:
			resident.state = InstanceReady
			resident.committed = false
			resident.generation = 0
			resident.lastActive = now
			resident.ttlRetry = time.Time{}
		default:
			resident.state = InstanceSaturated
			resident.committed = false
			resident.generation = 0
		}
	}

	// Separate live waiters from ones already gone or over deadline so the
	// fanout decision counts only callers it can actually serve.
	live := make([]HandlerReq, 0, len(sw.waiters))
	for _, waiter := range sw.waiters {
		if s.expiredPlacementWaiter(waiter, now) {
			continue
		}
		if reqCancelled(waiter) {
			s.logger.Debugf("%s: dropping cancelled waiter for %s at swap completion", s.name, ev.ModelID)
			s.forgetPlacementDeadline(waiter)
			s.release(logical)
			s.updateManualRequest(waiter, "cancelled", "", "client cancelled during model load")
			continue
		}
		live = append(live, waiter)
	}
	if ready && placementHasInferenceWaiter(live) {
		if resident := s.placement.residents[ev.ModelID]; resident != nil {
			if elapsed := now.Sub(resident.loadStarted); elapsed > 0 {
				s.observeReplicaLoad(logical, elapsed)
			}
		}
	}

	if !ready {
		if s.retryFailedPlacement(sw, logical, live, confirmedStopped, inventoryOK, ev.Err, now) {
			return
		}
		for _, waiter := range live {
			err := ev.Err
			if err == nil {
				if !inventoryOK {
					err = fmt.Errorf("%s: GPU inventory changed since placement was enabled", s.name)
				} else {
					err = fmt.Errorf("%s: model %s not ready after placement load (state %v)", s.name, ev.ModelID, state)
				}
			}
			s.logger.Debugf("%s: swap done %s did not become ready (state %v), failing waiter", s.name, ev.ModelID, state)
			s.forgetPlacementDeadline(waiter)
			s.release(logical)
			s.updateManualRequest(waiter, "error", "", err.Error())
			s.effects.GrantError(waiter, err)
		}
	} else if decision, fanout := s.fanoutReplicaPlanForWaiters(ev.ModelID, logical, live, now); fanout {
		// The queued excess must wait for a real slot, so the queue is not
		// drained in the same cycle that spreads the burst.
		s.startPlacementFanout(ev.ModelID, logical, live, decision, now)
		return
	} else {
		for _, waiter := range live {
			resident := s.placement.residents[ev.ModelID]
			if resident != nil && !s.requestCanUsePlacement(waiter, logical, ev.ModelID, resident.vector) {
				s.enqueue(waiter)
				continue
			}
			if s.inFlight[ev.ModelID] >= s.limit(logical) {
				s.logger.Debugf("%s: queuing waiter for %s (instance at concurrency limit)", s.name, ev.ModelID)
				s.enqueue(waiter)
				continue
			}
			s.grantPhysical(waiter, ev.ModelID, logical)
		}
	}
	s.reconcileResidents(now)
	s.reconcileReplicaDrains(now)
	s.drainQueuePlacement()
}

// retryFailedPlacement requeues live waiters once after a failed individual
// GPU load, but only after the process is confirmed stopped and the inventory
// still matches. The retry keeps the original reservation/deadline and rules
// out both the failed GPU and split/replica fallbacks.
func (s *FIFO) retryFailedPlacement(sw *activeSwap, canonical string, waiters []HandlerReq, confirmedStopped, inventoryOK bool, loadErr error, now time.Time) bool {
	var decisionErr PlacementDecisionError
	if errors.As(loadErr, &decisionErr) && (decisionErr.Reason == ReasonGPUOffline || decisionErr.Reason == ReasonCircuitOpen) {
		return false
	}
	if sw == nil || sw.placement == nil || sw.placementRetries > 0 || !confirmedStopped || !inventoryOK || len(waiters) == 0 {
		return false
	}
	model, ok := s.placement.cfg.Models[canonical]
	if !ok || model.Request.Single <= 0 {
		return false
	}
	decision := sw.placement
	if decision.Action != ActionLoad || (decision.Reason != ReasonDirectSingle && decision.Reason != ReasonEvictSingle) ||
		len(decision.GPUs) != 1 || positiveVectorEntries(decision.Vector) != 1 {
		return false
	}
	failedGPU := ""
	for i, bytes := range decision.Vector {
		if bytes <= 0 {
			continue
		}
		if i >= len(s.placement.gpuOrder) {
			return false
		}
		failedGPU = s.placement.gpuOrder[i]
	}
	if failedGPU == "" || decision.GPUs[0] != failedGPU {
		return false
	}

	retryWaiters := make([]HandlerReq, len(waiters))
	for i, waiter := range waiters {
		waiter.placementRetries = sw.placementRetries + 1
		waiter.placementExcludedGPU = failedGPU
		waiter.ContextTokens = decision.Context
		retryWaiters[i] = waiter
	}
	s.logger.Debugf("%s: retrying failed single-GPU load for %s on an alternate GPU; excluding %s", s.name, canonical, failedGPU)
	s.queued = append(retryWaiters, s.queued...)
	broadcastQueuePositions(s.queued)
	s.reconcileResidents(now)
	s.drainQueuePlacement()
	return true
}

// onServeDonePlacement records last activity at request completion and retries
// the queue once the model is idle, mirroring the legacy counters.
func (s *FIFO) onServeDonePlacement(ev ServeDoneEvent) {
	logical := s.logicalForKey(ev.ModelID)
	s.inFlight[ev.ModelID]--
	s.release(logical)

	now := s.placement.cfg.Clock()
	if ev.Inference {
		if start, ok := s.placement.serviceStarts[ev.RequestID]; ok {
			elapsed := now.Sub(start.at)
			delete(s.placement.serviceStarts, ev.RequestID)
			if elapsed > 0 {
				s.observeReplicaService(logical, start.physical, elapsed)
			}
		}
	}
	if resident := s.placement.residents[ev.ModelID]; resident != nil {
		resident.lastActive = now
		resident.ttlRetry = time.Time{}
	}
	if record, ok := s.placement.manualRequests[ev.RequestID]; ok && ev.RequestID != "" {
		record.State = "completed"
		s.placement.manualRequests[ev.RequestID] = record
		s.pruneManualRequestHistory()
	}
	if s.inFlight[ev.ModelID] <= 0 {
		delete(s.inFlight, ev.ModelID)
		if _, resident := s.placement.residents[ev.ModelID]; !resident {
			delete(s.placement.logicalByPhysical, ev.ModelID)
		}
	}
	// A freed slot may still leave the instance below its limit with other
	// requests in flight, so the queue is retried on every completion.
	s.reconcileResidents(now)
	s.drainQueuePlacement()
}

func (s *FIFO) observeReplicaLoad(logical string, sample time.Duration) {
	t := s.placement.timings[logical]
	t.load, t.loads = exponentialMovingAverage(t.load, t.loads, sample)
	s.placement.timings[logical] = t
}

func (s *FIFO) observeReplicaService(logical, physical string, sample time.Duration) {
	t := s.placement.timings[logical]
	t.service, t.services = exponentialMovingAverage(t.service, t.services, sample)
	s.placement.timings[logical] = t
	if resident := s.placement.residents[physical]; resident != nil {
		resident.serviceTime, resident.serviceCount = exponentialMovingAverage(resident.serviceTime, resident.serviceCount, sample)
	}
}

func placementHasInferenceWaiter(waiters []HandlerReq) bool {
	for _, waiter := range waiters {
		if waiter.Inference {
			return true
		}
	}
	return false
}

func exponentialMovingAverage(mean time.Duration, count int, sample time.Duration) (time.Duration, int) {
	if count <= 0 {
		return sample, 1
	}
	delta := (sample - mean) / 4
	if delta == 0 && sample != mean {
		if sample > mean {
			delta = 1
		} else {
			delta = -1
		}
	}
	mean += delta
	if count < math.MaxInt {
		count++
	}
	return mean, count
}

// onCancelPlacement prunes a disconnected caller from the queue and from every
// load's waiters, releasing its slot exactly once. The load itself keeps its
// committed resident until completion even if it was the last waiter.
func (s *FIFO) onCancelPlacement(req HandlerReq) {
	removed := false
	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, queued := range s.queued {
			if queued.Respond == req.Respond {
				removed = true
				s.forgetPlacementDeadline(queued)
				s.release(s.placement.canonical(queued.Model))
				continue
			}
			kept = append(kept, queued)
		}
		s.queued = kept
	}

	for _, sw := range s.active {
		filtered := sw.waiters[:0]
		for _, waiter := range sw.waiters {
			if waiter.Respond == req.Respond {
				removed = true
				s.forgetPlacementDeadline(waiter)
				s.release(s.placement.canonical(waiter.Model))
				continue
			}
			filtered = append(filtered, waiter)
		}
		sw.waiters = filtered
	}

	if removed {
		s.updateManualRequest(req, "cancelled", "", "client cancelled before dispatch")
		s.logger.Debugf("%s: cancelled request for model %s pruned from placement scheduler", s.name, req.Model)
		broadcastQueuePositions(s.queued)
		s.reconcileReplicaDrains(s.placement.cfg.Clock())
		s.releaseContextTransition(req)
		s.releasePlacementClaim(req)
		s.drainQueuePlacement()
	}
}

// onUnloadPlacement cancels loads for the targets, stops the processes, then
// drops their residents so the next request replans rather than reusing a
// stopped instance.
func (s *FIFO) onUnloadPlacement(targets []string, timeout time.Duration) {
	unloadErr := fmt.Errorf("%s: model unloaded", s.name)
	targetsSet := make(map[string]bool, len(targets))
	for _, id := range targets {
		canonical := s.placement.canonical(id)
		if canonical == "" {
			canonical = id
		}
		targetsSet[canonical] = true
		// Unloading a logical model stops every copy; the replica key is only
		// added for models that opted into replication.
		if s.placement.cfg.Models[canonical].MaxReplicas >= 2 {
			targetsSet[ReplicaKey(canonical)] = true
		}
	}

	for id := range targetsSet {
		if id == s.placement.canonical(id) {
			delete(s.placement.moves, id)
			for _, resident := range s.placement.residents {
				if resident.drainFor == id {
					resident.draining, resident.drainFor, resident.drainRetry = false, "", time.Time{}
				}
			}
		}
		sw, ok := s.active[id]
		if !ok || sw.placement == nil {
			continue
		}
		logical := s.logicalForKey(id)
		sw.cancel()
		for _, waiter := range sw.waiters {
			s.forgetPlacementDeadline(waiter)
			s.releaseContextTransition(waiter)
			s.release(logical)
			s.updateManualRequest(waiter, "error", "", unloadErr.Error())
			s.effects.GrantError(waiter, unloadErr)
		}
		delete(s.active, id)
	}

	if len(s.queued) > 0 {
		kept := s.queued[:0]
		for _, waiter := range s.queued {
			canonical := s.placement.canonical(waiter.Model)
			if targetsSet[canonical] {
				s.forgetPlacementDeadline(waiter)
				s.releaseContextTransition(waiter)
				s.release(canonical)
				s.updateManualRequest(waiter, "error", "", unloadErr.Error())
				s.effects.GrantError(waiter, unloadErr)
				continue
			}
			kept = append(kept, waiter)
		}
		s.queued = kept
	}

	physicalTargets := make([]string, 0, len(targetsSet))
	for id := range targetsSet {
		physicalTargets = append(physicalTargets, id)
	}
	// Sort for deterministic effect processing
	sort.Strings(physicalTargets)
	s.effects.StopProcesses(timeout, physicalTargets)
	for id := range targetsSet {
		// The physical mapping survives: a caller already granted on this
		// process still reports OnServeDone after the unload.
		delete(s.placement.residents, id)
		if id == s.placement.canonical(id) {
			delete(s.placement.contextTransitions, id)
		}
	}
	now := s.placement.cfg.Clock()
	s.reconcileResidents(now)
	s.drainQueuePlacement()
}

// onShutdownPlacement releases every waiter and resident. Teardown itself is
// the baseRouter's responsibility.
func (s *FIFO) onShutdownPlacement(err error) {
	for _, sw := range s.active {
		logical := s.logicalForKey(sw.modelID)
		sw.cancel()
		for _, waiter := range sw.waiters {
			s.release(logical)
			s.updateManualRequest(waiter, "error", "", err.Error())
			s.effects.GrantError(waiter, err)
		}
	}
	for _, waiter := range s.queued {
		canonical := s.placement.canonical(waiter.Model)
		s.release(canonical)
		s.updateManualRequest(waiter, "error", "", err.Error())
		s.effects.GrantError(waiter, err)
	}
	s.active = make(map[string]*activeSwap)
	s.queued = nil
	s.placement.claim = nil
	s.placement.residents = make(map[string]*placementResident)
	s.placement.logicalByPhysical = make(map[string]string)
	s.placement.deadlines = make(map[chan HandlerResp]placementDeadline)
	s.placement.arrivals = make(map[chan HandlerResp]time.Time)
}

// evictionsPlacement is advisory and read-only: it plans each target with the
// same inputs an arriving request would use, but never queues, starts or stops
// anything, and never reconciles scheduler state.
func (s *FIFO) evictionsPlacement(targets []string) map[string]Eviction {
	out := make(map[string]Eviction, len(targets))
	now := s.placement.cfg.Clock()
	for _, target := range targets {
		canonical := s.placement.canonical(target)
		if canonical == "" {
			continue
		}
		state, ok := s.effects.ModelState(canonical)
		if !ok {
			continue
		}
		if sw, _ := s.placementLoadFor(canonical, ""); sw != nil && state != process.StateReady {
			state = process.StateStarting
		}
		decision, ok := s.placementPlan(canonical, now)
		if !ok {
			continue
		}
		var cost int64
		for _, victim := range decision.Victims {
			cost += s.costs[victim.LogicalID]
		}
		out[target] = Eviction{Models: victimIDs(decision), Cost: cost, State: state}
	}
	return out
}

func victimIDs(decision Decision) []string {
	if decision.Action != ActionLoad || len(decision.Victims) == 0 {
		return nil
	}
	ids := make([]string, 0, len(decision.Victims))
	for _, victim := range decision.Victims {
		ids = append(ids, victim.LogicalID)
	}
	return ids
}

func stoppedProcess(state process.ProcessState) bool {
	switch state {
	case process.StateStopped, process.StateShutdown:
		return true
	default:
		return false
	}
}
