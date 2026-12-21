package scheduler

import (
	"fmt"
	"math"
	"sort"
	"time"
)

const defaultUtilizationMaxAge = 5 * time.Second

// Action is the physical outcome chosen for one request.
type Action string

const (
	ActionReuse  Action = "reuse"
	ActionWait   Action = "wait"
	ActionReject Action = "reject"
	ActionLoad   Action = "load"
)

// Reason explains why a Decision was produced.
type Reason string

const (
	ReasonCompatibleReady     Reason = "compatible-ready"
	ReasonCompatibleLoading   Reason = "compatible-loading"
	ReasonCompatibleSaturated Reason = "compatible-saturated"
	ReasonCompatibleCommitted Reason = "compatible-committed"
	ReasonContextMismatch     Reason = "context-mismatch"
	ReasonDirectSingle        Reason = "direct-single"
	ReasonEvictSingle         Reason = "evict-single"
	ReasonDirectSplit         Reason = "direct-split"
	ReasonEvictSplit          Reason = "evict-split"
	ReasonTemporaryCapacity   Reason = "temporary-capacity"
	ReasonExternalPressure    Reason = "external-pressure"
	ReasonReservationPressure Reason = "reservation-pressure"
	ReasonImpossible          Reason = "impossible"
	ReasonInvalidInput        Reason = "invalid-input"
	ReasonGPUOffline          Reason = "gpu-offline"
	ReasonCircuitOpen         Reason = "gpu-start-circuit-open"
	ReasonRetainedByDemand    Reason = "retained-by-demand"
)

// ProcessSignature identifies the physical process a logical model needs.
// Two requests may share a resident only when both their logical identity and
// this signature match.
type ProcessSignature struct {
	Weights      string
	Quantization string
	Backend      string
	Context      int
	Options      string
}

// Utilization is one GPU processing-load sample.
type Utilization struct {
	Percent   float64
	SampledAt time.Time
	Valid     bool
}

// GPU is one stable, ranked device with heterogeneous capacity and pressure.
// Rank is the configured order: lower ranks are preferred on ties.
type GPU struct {
	UUID              string
	Rank              int
	Capacity          int64
	Margin            int64
	External          int64
	Active            bool
	Offline           bool
	Suspect           bool
	AutoCapacity      bool
	UnavailableReason string
	MemoryFresh       bool
	Utilization       Utilization
}

// InstanceState is the physical state of a resident process.
type InstanceState string

const (
	InstanceReady     InstanceState = "ready"
	InstanceLoading   InstanceState = "loading"
	InstanceSaturated InstanceState = "saturated"
)

// Instance is one resident (or loading) process. Vector is indexed by the
// Snapshot.GPUs slice order. Active counts requests currently being served.
type Instance struct {
	Key                 string
	LogicalID           string
	Signature           ProcessSignature
	State               InstanceState
	Vector              []int64
	Active              int
	ServiceTime         time.Duration
	Demand              float64
	Protected           bool
	ConfiguredProtected bool
	Transitioning       bool
	Committed           bool
	Draining            bool
	Opportunistic       bool
	LastActive          time.Time
}

// Reservation is capacity claimed by a pending load that is not yet an
// Instance. Reservations sharing a Key with an Instance are already counted by
// that Instance; duplicate reservation Keys are counted once.
type Reservation struct {
	Key    string
	Vector []int64
}

// Snapshot is an immutable view of the physical world at one instant.
type Snapshot struct {
	GPUs         []GPU
	Instances    []Instance
	Reservations []Reservation
	// WaitAge is the time the FIFO request being planned has spent queued.
	WaitAge time.Duration
}

// Request is the physical demand of one logical model.
// Single is the bytes needed for a one-GPU instance. Split, when non-nil, is a
// complete per-GPU vector for one indivisible distributed instance.
type Request struct {
	LogicalID   string
	Signature   ProcessSignature
	Single      int64
	SingleByGPU []int64
	Split       []int64
}

func (r Request) singleForGPU(gpu int) int64 {
	if gpu >= 0 && gpu < len(r.SingleByGPU) && r.SingleByGPU[gpu] > r.Single {
		return r.SingleByGPU[gpu]
	}
	return r.Single
}

// Victim is one exact resident that must be stopped for a load plan.
type Victim struct {
	Instance   string
	LogicalID  string
	Vector     []int64
	LastActive time.Time
}

// Deficit is one GPU's missing bytes when no plan is possible.
type Deficit struct {
	GPU   string
	Bytes int64
}

// Decision is the planner result. Vector, GPUs and Victims describe a load;
// Deficit describes the GPUs that prevented a load for wait/reject outcomes.
type Decision struct {
	Action   Action
	Reason   Reason
	Detail   string
	Instance string
	GPUs     []string
	Vector   []int64
	Victims  []Victim
	Deficit  []Deficit
	// Context is the context size the decision was planned for. A load hands
	// it to the process; zero means the model's configured context.
	Context int
}

// PhysicalPlanner is a pure placement planner. It reads only its arguments and
// never mutates the snapshot or request. UtilizationMaxAge controls when a
// sample is considered stale; zero uses the package default.
type PhysicalPlanner struct {
	UtilizationMaxAge time.Duration
	EvictionPolicy    string
}

// Plan chooses reuse, wait, reject, or a complete load plan.
func (p PhysicalPlanner) Plan(now time.Time, snapshot Snapshot, req Request) Decision {
	if p.UtilizationMaxAge <= 0 {
		p.UtilizationMaxAge = defaultUtilizationMaxAge
	}
	if detail := validatePlacementInput(snapshot, req); detail != "" {
		return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: detail}
	}

	if detail := conflictingSignature(snapshot, req); detail != "" {
		return Decision{Action: ActionReject, Reason: ReasonContextMismatch, Detail: detail}
	}

	if inst, ok := compatibleInstance(snapshot, req); ok {
		if inst.Committed {
			return Decision{Action: ActionWait, Reason: ReasonCompatibleCommitted, Instance: inst.Key}
		}
		switch inst.State {
		case InstanceReady:
			return Decision{Action: ActionReuse, Reason: ReasonCompatibleReady, Instance: inst.Key}
		case InstanceLoading:
			return Decision{Action: ActionWait, Reason: ReasonCompatibleLoading, Instance: inst.Key}
		case InstanceSaturated:
			return Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Instance: inst.Key}
		}
	}

	_, avail := placementResources(snapshot)
	if decision, ok := negativeAvailabilityDecision(snapshot, avail, req); ok {
		return decision
	}

	order := gpuOrder(snapshot)

	if req.Single > 0 {
		if gi, ok := p.directSingle(snapshot, avail, order, req, now); ok {
			vector := make([]int64, len(snapshot.GPUs))
			vector[gi] = req.singleForGPU(gi)
			return loadDecision(snapshot, vector, []int{gi}, nil, nil, ReasonDirectSingle)
		}
		if plan, ok, retained := p.evictSingle(snapshot, avail, order, req); retained {
			return Decision{Action: ActionWait, Reason: ReasonRetainedByDemand, Detail: "a lower-demand busy/loading resident is being retained"}
		} else if ok {
			vector := make([]int64, len(snapshot.GPUs))
			vector[plan.gpu] = req.singleForGPU(plan.gpu)
			deficit := singleDeficit(snapshot, avail, plan.gpu, req.singleForGPU(plan.gpu))
			return loadDecision(snapshot, vector, []int{plan.gpu}, plan.victims, deficit, ReasonEvictSingle)
		}
	}

	if req.Split != nil {
		if directSplitFits(snapshot, avail, req.Split) {
			return loadDecision(snapshot, req.Split, positiveGPUs(snapshot, order, req.Split), nil, nil, ReasonDirectSplit)
		}
		if plan, ok := splitEviction(snapshot, avail, req); ok {
			deficit := splitDeficit(snapshot, avail, req.Split)
			return loadDecision(snapshot, req.Split, positiveGPUs(snapshot, order, req.Split), plan.victims, deficit, ReasonEvictSplit)
		}
	}

	return noPlanDecision(snapshot, avail, req)
}

// negativeAvailabilityDecision blocks new placements while any GPU is already
// over capacity. Reuse of a ready, healthy instance is resolved before this.
func negativeAvailabilityDecision(snapshot Snapshot, avail []int64, req Request) (Decision, bool) {
	negative := false
	for _, available := range avail {
		if available < 0 {
			negative = true
			break
		}
	}
	if !negative {
		return Decision{}, false
	}
	deficit := requestDeficit(snapshot, avail, req)
	if !futureFeasible(snapshot, req, false, false) {
		return Decision{Action: ActionReject, Reason: ReasonImpossible, Deficit: deficit}, true
	}

	reason := ReasonTemporaryCapacity
	switch {
	case !overcommitted(snapshot, false, true):
		reason = ReasonExternalPressure
	case !overcommitted(snapshot, true, false):
		reason = ReasonReservationPressure
	}
	return Decision{Action: ActionWait, Reason: reason, Deficit: deficit}, true
}

func overcommitted(snapshot Snapshot, includeExternal, includeReservations bool) bool {
	vectors := make([][]int64, 0, len(snapshot.Instances)+len(snapshot.Reservations))
	instanceKeys := make(map[string]bool, len(snapshot.Instances))
	for _, inst := range snapshot.Instances {
		instanceKeys[inst.Key] = true
		vectors = append(vectors, inst.Vector)
	}
	if includeReservations {
		seen := make(map[string]bool, len(snapshot.Reservations))
		for _, reservation := range snapshot.Reservations {
			if instanceKeys[reservation.Key] || seen[reservation.Key] {
				continue
			}
			seen[reservation.Key] = true
			vectors = append(vectors, reservation.Vector)
		}
	}
	for i, gpu := range snapshot.GPUs {
		external := int64(0)
		if includeExternal {
			external = gpu.External
		}
		if availableFromCapacity(gpu, i, external, vectors...) < 0 {
			return true
		}
	}
	return false
}

func conflictingSignature(snapshot Snapshot, req Request) string {
	for _, inst := range snapshot.Instances {
		if inst.LogicalID == req.LogicalID && !inst.Draining && inst.Signature != req.Signature {
			return fmt.Sprintf("logical identity %q is resident with an incompatible process signature", req.LogicalID)
		}
	}
	return ""
}

func validatePlacementInput(snapshot Snapshot, req Request) string {
	n := len(snapshot.GPUs)
	if n == 0 {
		return "snapshot has no GPUs"
	}

	uuids := make(map[string]bool, n)
	ranks := make(map[int]bool, n)
	for i, g := range snapshot.GPUs {
		if g.UUID == "" {
			return fmt.Sprintf("gpu[%d] has an empty UUID", i)
		}
		if uuids[g.UUID] {
			return fmt.Sprintf("duplicate GPU UUID %q", g.UUID)
		}
		uuids[g.UUID] = true
		if ranks[g.Rank] {
			return fmt.Sprintf("duplicate GPU rank %d", g.Rank)
		}
		ranks[g.Rank] = true
		if g.Capacity <= 0 {
			return fmt.Sprintf("gpu %q has non-positive capacity", g.UUID)
		}
		if g.Margin < 0 || g.External < 0 {
			return fmt.Sprintf("gpu %q has negative margin or external memory", g.UUID)
		}
		if g.Margin > g.Capacity {
			return fmt.Sprintf("gpu %q margin exceeds capacity", g.UUID)
		}
		if g.Utilization.Valid {
			percent := g.Utilization.Percent
			if math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || percent > 100 {
				return fmt.Sprintf("gpu %q has utilization %v outside [0,100]", g.UUID, percent)
			}
		}
	}

	keys := make(map[string]bool, len(snapshot.Instances))
	instanceVectors := make(map[string][]int64, len(snapshot.Instances))
	for i, inst := range snapshot.Instances {
		if inst.Key == "" {
			return fmt.Sprintf("instance[%d] has an empty key", i)
		}
		if keys[inst.Key] {
			return fmt.Sprintf("duplicate instance key %q", inst.Key)
		}
		keys[inst.Key] = true
		instanceVectors[inst.Key] = inst.Vector
		if len(inst.Vector) != n {
			return fmt.Sprintf("instance %q vector length %d, want %d", inst.Key, len(inst.Vector), n)
		}
		if negativeVector(inst.Vector) {
			return fmt.Sprintf("instance %q has a negative vector entry", inst.Key)
		}
		if inst.Active < 0 {
			return fmt.Sprintf("instance %q has negative active requests", inst.Key)
		}
		switch inst.State {
		case InstanceReady, InstanceLoading, InstanceSaturated:
		default:
			return fmt.Sprintf("instance %q has unknown state %q", inst.Key, inst.State)
		}
	}

	reservationVectors := make(map[string][]int64, len(snapshot.Reservations))
	for i, reservation := range snapshot.Reservations {
		if reservation.Key == "" {
			return fmt.Sprintf("reservation[%d] has an empty key", i)
		}
		if len(reservation.Vector) != n {
			return fmt.Sprintf("reservation %q vector length %d, want %d", reservation.Key, len(reservation.Vector), n)
		}
		if negativeVector(reservation.Vector) {
			return fmt.Sprintf("reservation %q has a negative vector entry", reservation.Key)
		}
		if previous, ok := reservationVectors[reservation.Key]; ok {
			if !equalVector(previous, reservation.Vector) {
				return fmt.Sprintf("reservation key %q has conflicting vectors", reservation.Key)
			}
		} else {
			reservationVectors[reservation.Key] = reservation.Vector
		}
		if resident, ok := instanceVectors[reservation.Key]; ok {
			if !equalVector(resident, reservation.Vector) {
				return fmt.Sprintf("reservation %q conflicts with resident vector", reservation.Key)
			}
		}
	}

	if req.LogicalID == "" {
		return "request has an empty logical identity"
	}
	if req.Single < 0 {
		return "request single-GPU demand is negative"
	}
	if len(req.SingleByGPU) != 0 && len(req.SingleByGPU) != n {
		return fmt.Sprintf("request single-GPU demand vector length %d, want %d", len(req.SingleByGPU), n)
	}
	if negativeVector(req.SingleByGPU) {
		return "request single-GPU demand vector has a negative entry"
	}
	if req.Split != nil {
		if len(req.Split) != n {
			return fmt.Sprintf("request split vector length %d, want %d", len(req.Split), n)
		}
		if negativeVector(req.Split) {
			return "request split vector has a negative entry"
		}
		positive := 0
		for _, bytes := range req.Split {
			if bytes > 0 {
				positive++
			}
		}
		if positive < 2 {
			return "request split vector must span at least two GPUs"
		}
	}
	if req.Single == 0 && req.Split == nil {
		return "request has no memory demand"
	}
	return ""
}

func negativeVector(vector []int64) bool {
	for _, bytes := range vector {
		if bytes < 0 {
			return true
		}
	}
	return false
}

func equalVector(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func compatibleInstance(snapshot Snapshot, req Request) (Instance, bool) {
	var best Instance
	bestRank := 6
	found := false
	for _, inst := range snapshot.Instances {
		if inst.LogicalID != req.LogicalID || inst.Signature != req.Signature || inst.Draining || !instanceHasAvailableGPUs(snapshot, inst) {
			continue
		}
		rank := instanceStateRank(inst)
		if !found || rank < bestRank || (rank == bestRank && inst.Key < best.Key) {
			best = inst
			bestRank = rank
			found = true
		}
	}
	return best, found
}

func instanceHasAvailableGPUs(snapshot Snapshot, inst Instance) bool {
	for i, bytes := range inst.Vector {
		if bytes > 0 && (i >= len(snapshot.GPUs) || snapshot.GPUs[i].Offline || snapshot.GPUs[i].Suspect) {
			return false
		}
	}
	return true
}

func instanceStateRank(inst Instance) int {
	rank := 3
	switch inst.State {
	case InstanceReady:
		rank = 0
	case InstanceLoading:
		rank = 1
	case InstanceSaturated:
		rank = 2
	}
	if inst.Committed {
		rank += 3
	}
	return rank
}

func gpuOrder(snapshot Snapshot) []int {
	order := make([]int, len(snapshot.GPUs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := snapshot.GPUs[order[i]], snapshot.GPUs[order[j]]
		if a.Rank != b.Rank {
			return a.Rank < b.Rank
		}
		return a.UUID < b.UUID
	})
	return order
}

// placementResources returns resident and reserved usage separately, then the
// combined used vector and available bytes per GPU. A reservation sharing a key
// with a resident is not counted twice; duplicate reservation keys count once.
// Available bytes are subtracted per vector instead of from a summed usage, so
// an overflowing sum cannot hide a negative remainder.
func placementResources(snapshot Snapshot) (used, avail []int64) {
	n := len(snapshot.GPUs)
	resident := make([]int64, n)
	reserved := make([]int64, n)
	vectors := make([][]int64, 0, len(snapshot.Instances)+len(snapshot.Reservations))
	instanceKeys := make(map[string]bool, len(snapshot.Instances))
	for _, inst := range snapshot.Instances {
		instanceKeys[inst.Key] = true
		vectors = append(vectors, inst.Vector)
		addVector(resident, inst.Vector)
	}
	seenReservations := make(map[string]bool, len(snapshot.Reservations))
	for _, reservation := range snapshot.Reservations {
		if instanceKeys[reservation.Key] || seenReservations[reservation.Key] {
			continue
		}
		seenReservations[reservation.Key] = true
		vectors = append(vectors, reservation.Vector)
		addVector(reserved, reservation.Vector)
	}

	used = make([]int64, n)
	avail = make([]int64, n)
	for i, gpu := range snapshot.GPUs {
		used[i] = addClamp(resident[i], reserved[i])
		avail[i] = availableFromCapacity(gpu, i, gpu.External, vectors...)
	}
	return used, avail
}

// availableFromCapacity walks margin, external memory and every usage vector
// one subtraction at a time. Summing usage first would saturate at MaxInt64
// and leave a non-negative remainder even when the GPU is over capacity.
func availableFromCapacity(gpu GPU, index int, external int64, vectors ...[]int64) int64 {
	available := subClamp(subClamp(gpu.Capacity, gpu.Margin), external)
	for _, vector := range vectors {
		available = subClamp(available, vector[index])
	}
	return available
}

func addClamp(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

func subClamp(a, b int64) int64 {
	if b > 0 && a < math.MinInt64+b {
		return math.MinInt64
	}
	if b < 0 && a > math.MaxInt64+b {
		return math.MaxInt64
	}
	return a - b
}

func deficitBytes(need, avail int64) int64 {
	if avail >= need {
		return 0
	}
	return subClamp(need, avail)
}

func (p PhysicalPlanner) directSingle(snapshot Snapshot, avail []int64, order []int, req Request, now time.Time) (int, bool) {
	var candidates []int
	for _, gi := range order {
		if avail[gi] >= req.singleForGPU(gi) {
			candidates = append(candidates, gi)
		}
	}
	if len(candidates) == 0 {
		return 0, false
	}

	comparable := true
	for _, gi := range candidates {
		if !freshUtilization(snapshot.GPUs[gi].Utilization, now, p.UtilizationMaxAge) {
			comparable = false
			break
		}
	}

	best := candidates[0]
	for _, gi := range candidates[1:] {
		if preferDirectGPU(snapshot, gi, best, comparable) {
			best = gi
		}
	}
	return best, true
}

func freshUtilization(sample Utilization, now time.Time, maxAge time.Duration) bool {
	if !sample.Valid || sample.SampledAt.IsZero() {
		return false
	}
	age := now.Sub(sample.SampledAt)
	return age >= 0 && age <= maxAge
}

// preferDirectGPU reports whether a is a better direct placement than b.
// Inactive devices beat active ones (D05), then comparable fresh utilization
// beats stale/missing samples, then configured rank breaks ties (D01/D04).
func preferDirectGPU(snapshot Snapshot, a, b int, comparable bool) bool {
	ga, gb := snapshot.GPUs[a], snapshot.GPUs[b]
	activeA, activeB := gpuActive(snapshot, a), gpuActive(snapshot, b)
	if activeA != activeB {
		return !activeA
	}
	if comparable && ga.Utilization.Percent != gb.Utilization.Percent {
		return ga.Utilization.Percent < gb.Utilization.Percent
	}
	if ga.Rank != gb.Rank {
		return ga.Rank < gb.Rank
	}
	return ga.UUID < gb.UUID
}

// gpuActive combines the external GPU activity flag with any active request
// counted on an instance occupying that GPU, so a zero utilization sample
// cannot hide a resident that is still serving.
func gpuActive(snapshot Snapshot, gi int) bool {
	if snapshot.GPUs[gi].Active {
		return true
	}
	for _, inst := range snapshot.Instances {
		if inst.Active > 0 && inst.Vector[gi] > 0 {
			return true
		}
	}
	return false
}

type victimPlan struct {
	gpu     int
	victims []int
	newest  time.Time
}

func (p PhysicalPlanner) evictSingle(snapshot Snapshot, avail []int64, order []int, req Request) (victimPlan, bool, bool) {
	var best victimPlan
	found := false
	for _, gi := range order {
		deficit := deficitBytes(req.singleForGPU(gi), avail[gi])
		if deficit <= 0 {
			continue
		}
		plan, ok := singleVictims(snapshot, gi, deficit)
		if !ok {
			continue
		}
		if !found || betterSinglePlan(snapshot, plan, best, p.EvictionPolicy == "demand") {
			best = plan
			found = true
		}
	}
	if found && p.EvictionPolicy == "demand" && snapshot.WaitAge < 60*time.Second && retainedByDemand(snapshot, best, req) {
		return victimPlan{}, false, true
	}
	return best, found, false
}

func singleVictims(snapshot Snapshot, gpu int, deficit int64) (victimPlan, bool) {
	var eligible []int
	for i, inst := range snapshot.Instances {
		if inst.Vector[gpu] > 0 && evictable(inst) {
			eligible = append(eligible, i)
		}
	}
	sortVictimsByLRU(snapshot, eligible)

	var selected []int
	var freed int64
	for _, idx := range eligible {
		selected = append(selected, idx)
		freed = addClamp(freed, snapshot.Instances[idx].Vector[gpu])
		if freed >= deficit {
			deficitVector := make([]int64, len(snapshot.GPUs))
			deficitVector[gpu] = deficit
			selected = pruneVictims(snapshot, selected, deficitVector)
			return victimPlan{gpu: gpu, victims: selected, newest: newestLastActive(snapshot, selected)}, true
		}
	}
	return victimPlan{}, false
}

func betterSinglePlan(snapshot Snapshot, a, b victimPlan, byDemand bool) bool {
	if ap, bp := planHasOpportunistic(snapshot, a.victims), planHasOpportunistic(snapshot, b.victims); ap != bp {
		return ap
	}
	if byDemand {
		ad, bd := planDemand(snapshot, a.victims), planDemand(snapshot, b.victims)
		if ad != bd {
			return ad < bd
		}
	}
	if !a.newest.Equal(b.newest) {
		return a.newest.Before(b.newest)
	}
	ga, gb := snapshot.GPUs[a.gpu], snapshot.GPUs[b.gpu]
	if ga.Rank != gb.Rank {
		return ga.Rank < gb.Rank
	}
	return ga.UUID < gb.UUID
}

func planDemand(snapshot Snapshot, victims []int) float64 {
	seen := make(map[string]bool, len(victims))
	var demand float64
	for _, index := range victims {
		if index < 0 || index >= len(snapshot.Instances) {
			continue
		}
		instance := snapshot.Instances[index]
		if seen[instance.LogicalID] {
			continue
		}
		seen[instance.LogicalID] = true
		demand += instance.Demand
	}
	return demand
}

func retainedByDemand(snapshot Snapshot, plan victimPlan, request Request) bool {
	victims := make(map[int]bool, len(plan.victims))
	for _, index := range plan.victims {
		victims[index] = true
	}
	for _, victimIndex := range plan.victims {
		victim := snapshot.Instances[victimIndex]
		if victim.Protected || victim.LogicalID == request.LogicalID {
			continue
		}
		for residentIndex, resident := range snapshot.Instances {
			if victims[residentIndex] || resident.Protected || resident.LogicalID == victim.LogicalID || resident.LogicalID == request.LogicalID ||
				resident.Active <= 0 && resident.State == InstanceReady {
				continue
			}
			if victim.Demand > resident.Demand*1.5 && requestFitsWithoutInstance(snapshot, residentIndex, request) {
				return true
			}
		}
	}
	return false
}

func requestFitsWithoutInstance(snapshot Snapshot, instanceIndex int, request Request) bool {
	if instanceIndex < 0 || instanceIndex >= len(snapshot.Instances) || request.Single <= 0 {
		return false
	}
	for gpuIndex, gpu := range snapshot.GPUs {
		bytes := request.singleForGPU(gpuIndex)
		vectors := make([][]int64, 0, len(snapshot.Instances))
		for i, instance := range snapshot.Instances {
			if i != instanceIndex {
				vectors = append(vectors, instance.Vector)
			}
		}
		for _, reservation := range snapshot.Reservations {
			vectors = append(vectors, reservation.Vector)
		}
		if availableFromCapacity(gpu, gpuIndex, gpu.External, vectors...) >= bytes {
			return true
		}
	}
	return false
}

func planHasOpportunistic(snapshot Snapshot, idxs []int) bool {
	for _, idx := range idxs {
		if snapshot.Instances[idx].Opportunistic {
			return true
		}
	}
	return false
}

func splitEviction(snapshot Snapshot, avail []int64, req Request) (victimPlan, bool) {
	deficit := make([]int64, len(snapshot.GPUs))
	var deficitGPUs []int
	for i, need := range req.Split {
		if need <= 0 {
			continue
		}
		if missing := deficitBytes(need, avail[i]); missing > 0 {
			deficit[i] = missing
			deficitGPUs = append(deficitGPUs, i)
		}
	}
	if len(deficitGPUs) == 0 {
		return victimPlan{}, false
	}

	var eligible []int
	for i, inst := range snapshot.Instances {
		if !evictable(inst) {
			continue
		}
		for _, gi := range deficitGPUs {
			if inst.Vector[gi] > 0 {
				eligible = append(eligible, i)
				break
			}
		}
	}
	sortVictimsByLRU(snapshot, eligible)

	freed := make([]int64, len(snapshot.GPUs))
	var prefix []int
	covered := false
	for _, idx := range eligible {
		prefix = append(prefix, idx)
		addVector(freed, snapshot.Instances[idx].Vector)
		if covers(freed, deficit) {
			covered = true
			break
		}
	}
	if !covered {
		return victimPlan{}, false
	}

	selected := pruneVictims(snapshot, prefix, deficit)
	return victimPlan{gpu: -1, victims: selected, newest: newestLastActive(snapshot, selected)}, true
}

func pruneVictims(snapshot Snapshot, selected []int, deficit []int64) []int {
	out := append([]int(nil), selected...)
	for i := 0; i < len(out); {
		trial := make([]int64, len(deficit))
		for j, idx := range out {
			if j == i {
				continue
			}
			addVector(trial, snapshot.Instances[idx].Vector)
		}
		if covers(trial, deficit) {
			out = append(out[:i], out[i+1:]...)
			continue
		}
		i++
	}
	return out
}

func addVector(dst, src []int64) {
	for i, bytes := range src {
		dst[i] = addClamp(dst[i], bytes)
	}
}

func covers(freed, deficit []int64) bool {
	for i, missing := range deficit {
		if missing > 0 && freed[i] < missing {
			return false
		}
	}
	return true
}

func evictable(inst Instance) bool {
	return inst.State == InstanceReady && inst.Active == 0 && !inst.Protected && !inst.Committed
}

func sortVictimsByLRU(snapshot Snapshot, idxs []int) {
	sort.SliceStable(idxs, func(i, j int) bool {
		a, b := snapshot.Instances[idxs[i]], snapshot.Instances[idxs[j]]
		if a.Opportunistic != b.Opportunistic {
			return a.Opportunistic
		}
		if !a.LastActive.Equal(b.LastActive) {
			return a.LastActive.Before(b.LastActive)
		}
		return a.Key < b.Key
	})
}

func newestLastActive(snapshot Snapshot, idxs []int) time.Time {
	var newest time.Time
	first := true
	for _, idx := range idxs {
		last := snapshot.Instances[idx].LastActive
		if first || last.After(newest) {
			newest = last
			first = false
		}
	}
	return newest
}

func directSplitFits(snapshot Snapshot, avail, split []int64) bool {
	for i, need := range split {
		if need > 0 && avail[i] < need {
			return false
		}
	}
	return true
}

func positiveGPUs(snapshot Snapshot, order []int, vector []int64) []int {
	var gpus []int
	for _, gi := range order {
		if vector[gi] > 0 {
			gpus = append(gpus, gi)
		}
	}
	return gpus
}

func singleDeficit(snapshot Snapshot, avail []int64, gpu int, need int64) []Deficit {
	missing := deficitBytes(need, avail[gpu])
	if missing <= 0 {
		return nil
	}
	return []Deficit{{GPU: snapshot.GPUs[gpu].UUID, Bytes: missing}}
}

func splitDeficit(snapshot Snapshot, avail, split []int64) []Deficit {
	var deficits []Deficit
	for i, need := range split {
		if need <= 0 {
			continue
		}
		if missing := deficitBytes(need, avail[i]); missing > 0 {
			deficits = append(deficits, Deficit{GPU: snapshot.GPUs[i].UUID, Bytes: missing})
		}
	}
	return deficits
}

func loadDecision(snapshot Snapshot, vector []int64, gpus, victims []int, deficit []Deficit, reason Reason) Decision {
	decision := Decision{
		Action: ActionLoad,
		Reason: reason,
		Vector: append([]int64(nil), vector...),
	}
	for _, gi := range gpus {
		decision.GPUs = append(decision.GPUs, snapshot.GPUs[gi].UUID)
	}
	for _, idx := range victims {
		inst := snapshot.Instances[idx]
		decision.Victims = append(decision.Victims, Victim{
			Instance:   inst.Key,
			LogicalID:  inst.LogicalID,
			Vector:     append([]int64(nil), inst.Vector...),
			LastActive: inst.LastActive,
		})
	}
	if len(deficit) > 0 {
		decision.Deficit = append(decision.Deficit, deficit...)
	}
	return decision
}

func noPlanDecision(snapshot Snapshot, avail []int64, req Request) Decision {
	deficit := requestDeficit(snapshot, avail, req)
	if futureFeasible(snapshot, req, true, true) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Deficit: deficit}
	}
	if futureFeasible(snapshot, req, false, true) {
		return Decision{Action: ActionWait, Reason: ReasonExternalPressure, Deficit: deficit}
	}
	if futureFeasible(snapshot, req, true, false) {
		return Decision{Action: ActionWait, Reason: ReasonReservationPressure, Deficit: deficit}
	}
	if futureFeasible(snapshot, req, false, false) {
		return Decision{Action: ActionWait, Reason: ReasonTemporaryCapacity, Deficit: deficit}
	}
	return Decision{Action: ActionReject, Reason: ReasonImpossible, Deficit: deficit}
}

func requestDeficit(snapshot Snapshot, avail []int64, req Request) []Deficit {
	var deficits []Deficit
	if req.Single > 0 {
		for i, gpu := range snapshot.GPUs {
			if missing := deficitBytes(req.singleForGPU(i), avail[i]); missing > 0 {
				deficits = append(deficits, Deficit{GPU: gpu.UUID, Bytes: missing})
			}
		}
		return deficits
	}
	for i, need := range req.Split {
		if need <= 0 {
			continue
		}
		if missing := deficitBytes(need, avail[i]); missing > 0 {
			deficits = append(deficits, Deficit{GPU: snapshot.GPUs[i].UUID, Bytes: missing})
		}
	}
	return deficits
}

// futureFeasible asks whether the request could fit once every unprotected
// resident becomes evictable. External pressure and reservations are included
// only when requested, so callers can identify which pressure is blocking.
func futureFeasible(snapshot Snapshot, req Request, includeExternal, includeReservations bool) bool {
	n := len(snapshot.GPUs)
	protected := make([]int64, n)
	instanceKeys := make(map[string]bool, len(snapshot.Instances))
	for _, inst := range snapshot.Instances {
		instanceKeys[inst.Key] = true
		if inst.Protected {
			addVector(protected, inst.Vector)
		}
	}

	reserved := make([]int64, n)
	if includeReservations {
		seen := make(map[string]bool, len(snapshot.Reservations))
		for _, reservation := range snapshot.Reservations {
			if instanceKeys[reservation.Key] || seen[reservation.Key] {
				continue
			}
			seen[reservation.Key] = true
			addVector(reserved, reservation.Vector)
		}
	}

	avail := make([]int64, n)
	for i, gpu := range snapshot.GPUs {
		external := int64(0)
		if includeExternal {
			external = gpu.External
		}
		avail[i] = subClamp(subClamp(subClamp(subClamp(gpu.Capacity, gpu.Margin), external), protected[i]), reserved[i])
	}

	if req.Single > 0 {
		for i, available := range avail {
			if available >= req.singleForGPU(i) {
				return true
			}
		}
	}
	if req.Split != nil && directSplitFits(snapshot, avail, req.Split) {
		return true
	}
	return false
}
