package scheduler

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

var (
	ErrManualPlacementDisabled    = errors.New("manual placement is not enabled")
	ErrPlacementRequestNotFound   = errors.New("placement request not found")
	ErrPlacementRequestDispatched = errors.New("placement request already dispatched")
	ErrPlacementRevisionConflict  = errors.New("stale placement request revision")
	ErrPlacementMoveConflict      = errors.New("a different move is already pending")
	ErrPlacementMoveNotFound      = errors.New("placement move not found")
	ErrPlacementMoveBlocked       = errors.New("placement move is blocked")
	ErrPlacementReassignModel     = errors.New("placement reassignment cannot change the model")
	ErrPlacementInvalidInput      = errors.New("invalid manual placement request")
)

type PlacementDecisionError struct {
	Model  string
	Reason Reason
	Detail string
}

func (e PlacementDecisionError) Error() string {
	return fmt.Sprintf("placement rejected for %s: %s: %s", e.Model, e.Reason, e.Detail)
}

func (e PlacementDecisionError) StatusCode() int {
	if e.Reason == ReasonInvalidInput {
		return http.StatusBadRequest
	}
	if e.Reason == ReasonGPUOffline || e.Reason == ReasonCircuitOpen {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func (e PlacementDecisionError) Header() http.Header { return nil }

func (e PlacementDecisionError) Body() []byte {
	return swaputil.NewErrorEnvelope(e.StatusCode(), e.Error(), "").JSON()
}

// ManualGPUStatus exposes scheduler-accounted capacity without leaking prompts.
type ManualGPUStatus struct {
	UUID              string   `json:"uuid"`
	Capacity          int64    `json:"capacityBytes"`
	Used              *int64   `json:"usedBytes"`
	Reserved          *int64   `json:"reservedBytes"`
	Effective         *int64   `json:"effectiveBytes"`
	Load              *float64 `json:"loadPercent"`
	Fresh             bool     `json:"fresh"`
	MemoryFresh       bool     `json:"memoryFresh"`
	External          int64    `json:"externalBytes"`
	UnavailableReason string   `json:"unavailableReason,omitempty"`
}

type ManualInstanceStatus struct {
	Model    string        `json:"model"`
	ID       string        `json:"id"`
	Role     string        `json:"role"`
	State    InstanceState `json:"state"`
	Active   int           `json:"active"`
	Slots    int           `json:"slots"`
	GPUs     []string      `json:"gpus"`
	Draining bool          `json:"draining"`
}

type ManualRequestStatus struct {
	ID          string `json:"id"`
	Revision    uint64 `json:"revision"`
	Model       string `json:"model"`
	Client      string `json:"client,omitempty"`
	State       string `json:"state"`
	Destination string `json:"destination,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type ManualPlacementStatus struct {
	Models    []ManualModelStatus    `json:"models"`
	GPUs      []ManualGPUStatus      `json:"gpus"`
	Instances []ManualInstanceStatus `json:"instances"`
	Requests  []ManualRequestStatus  `json:"requests"`
	Moves     []ManualMoveStatus     `json:"moves"`
}

type ManualModelStatus struct {
	Model     string   `json:"model"`
	Mode      string   `json:"mode"`
	GPUs      []string `json:"gpus"`
	SplitGPUs []string `json:"splitGPUs"`
}

type ManualMoveStatus struct {
	Model string   `json:"model"`
	GPUs  []string `json:"gpus"`
	State string   `json:"state"`
}

// PlacementStatus returns a read-only scheduler snapshot.
func (s *FIFO) PlacementStatus() (ManualPlacementStatus, error) {
	if s.placement == nil {
		return ManualPlacementStatus{}, fmt.Errorf("manual placement is not enabled")
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return ManualPlacementStatus{}, fmt.Errorf("GPU inventory is unavailable")
	}
	used, available := placementResources(snapshot)
	out := ManualPlacementStatus{
		Models:    []ManualModelStatus{},
		GPUs:      []ManualGPUStatus{},
		Instances: []ManualInstanceStatus{},
		Requests:  []ManualRequestStatus{},
		Moves:     []ManualMoveStatus{},
	}
	now := s.placement.cfg.Clock()
	for i, gpu := range snapshot.GPUs {
		status := ManualGPUStatus{UUID: gpu.UUID, Capacity: gpu.Capacity, External: gpu.External, MemoryFresh: gpu.MemoryFresh, UnavailableReason: gpu.UnavailableReason}
		usedValue := used[i]
		reserved := int64(0)
		for _, r := range snapshot.Reservations {
			if i < len(r.Vector) {
				reserved = addClamp(reserved, r.Vector[i])
			}
		}
		if s.placement.claim != nil {
			reserved = addClamp(reserved, s.placement.claim.need[gpu.UUID])
		}
		effective := available[i]
		if effective < 0 {
			effective = 0
		}
		if reserved > 0 {
			effective -= reserved
			if effective < 0 {
				effective = 0
			}
		}
		status.Used, status.Reserved, status.Effective = &usedValue, &reserved, &effective
		if gpu.Utilization.Valid {
			load := gpu.Utilization.Percent
			status.Load = &load
			age := now.Sub(gpu.Utilization.SampledAt)
			maxAge := s.placement.planner.UtilizationMaxAge
			if maxAge <= 0 {
				maxAge = defaultUtilizationMaxAge
			}
			status.Fresh = age >= 0 && age <= maxAge
		}
		out.GPUs = append(out.GPUs, status)
	}
	for _, inst := range snapshot.Instances {
		role := "primary"
		if inst.Key == ReplicaKey(inst.LogicalID) && inst.Opportunistic {
			role = "replica"
		}
		if positiveVectorEntries(inst.Vector) > 1 {
			role = "split"
		}
		var gpus []string
		for i, bytes := range inst.Vector {
			if bytes > 0 {
				gpus = append(gpus, snapshot.GPUs[i].UUID)
			}
		}
		slots := s.placement.cfg.Models[inst.LogicalID].Slots
		if slots <= 0 {
			slots = s.limit(inst.LogicalID)
		}
		out.Instances = append(out.Instances, ManualInstanceStatus{Model: inst.LogicalID, ID: inst.Key, Role: role, State: inst.State, Active: inst.Active, Slots: slots, GPUs: gpus, Draining: inst.Draining})
	}
	modelIDs := make([]string, 0, len(s.placement.cfg.Models))
	for model := range s.placement.cfg.Models {
		modelIDs = append(modelIDs, model)
	}
	sort.Strings(modelIDs)
	for _, modelID := range modelIDs {
		model := s.placement.cfg.Models[modelID]
		mode := model.Policy.Mode
		if mode == "" {
			mode = "auto"
		}
		splitGPUs := make([]string, 0, len(model.Request.Split))
		for i, bytes := range model.Request.Split {
			if bytes > 0 && i < len(s.placement.gpuOrder) {
				splitGPUs = append(splitGPUs, s.placement.gpuOrder[i])
			}
		}
		policyGPUs := append([]string{}, model.Policy.GPUs...)
		out.Models = append(out.Models, ManualModelStatus{Model: modelID, Mode: mode, GPUs: policyGPUs, SplitGPUs: splitGPUs})
	}
	for _, req := range s.placement.manualRequests {
		if req.State == "pending" && req.Destination == "" {
			if model, ok := s.placement.cfg.Models[req.Model]; ok {
				req.Destination = strings.Join(model.Policy.GPUs, ",")
			}
		}
		out.Requests = append(out.Requests, req)
	}
	for model, policy := range s.placement.moves {
		state := "pending"
		for _, resident := range s.placement.residents {
			if resident.logicalID == model && resident.draining {
				state = "draining"
			}
			if resident.logicalID == model && resident.state == InstanceLoading && placementDecisionMatchesMove(s.placement, policy, &Decision{Vector: resident.vector}) {
				state = "loading"
			}
		}
		out.Moves = append(out.Moves, ManualMoveStatus{Model: model, GPUs: append([]string(nil), policy.GPUs...), State: state})
	}
	sort.Slice(out.Requests, func(i, j int) bool { return out.Requests[i].ID < out.Requests[j].ID })
	sort.Slice(out.Moves, func(i, j int) bool { return out.Moves[i].Model < out.Moves[j].Model })
	return out, nil
}

func (s *FIFO) updateManualRequest(req HandlerReq, state, destination, reason string) {
	if s.placement == nil || req.RequestID == "" {
		return
	}
	status := s.placement.manualRequests[req.RequestID]
	revision := req.Revision
	if status.Revision > revision {
		revision = status.Revision
	}
	status.ID, status.Revision, status.Model, status.Client = req.RequestID, revision, req.Model, req.Client
	status.State, status.Destination, status.Reason = state, destination, reason
	s.placement.manualRequests[req.RequestID] = status
	if isTerminalManualRequest(state) {
		s.pruneManualRequestHistory()
	}
}

func (s *FIFO) pruneManualRequestHistory() {
	const maxHistory = 50
	terminalCount := 0
	for _, id := range s.placement.manualRequestOrder {
		if isTerminalManualRequest(s.placement.manualRequests[id].State) {
			terminalCount++
		}
	}
	remove := terminalCount - maxHistory
	if remove <= 0 {
		return
	}
	kept := s.placement.manualRequestOrder[:0]
	for _, id := range s.placement.manualRequestOrder {
		if remove > 0 && isTerminalManualRequest(s.placement.manualRequests[id].State) {
			delete(s.placement.manualRequests, id)
			remove--
			continue
		}
		kept = append(kept, id)
	}
	s.placement.manualRequestOrder = kept
}

func isTerminalManualRequest(state string) bool {
	return state == "completed" || state == "cancelled" || state == "error"
}

// UpdatePlacementPolicy changes only future scheduler decisions. It does not
// move or stop an existing process.
func (s *FIFO) UpdatePlacementPolicy(model string, policy PlacementPolicy) error {
	if s.placement == nil {
		return ErrManualPlacementDisabled
	}
	current, ok := s.placement.cfg.Models[model]
	if !ok {
		return ErrModelNotFound
	}
	if policy.Mode == "instance" {
		return fmt.Errorf("%w: instance is a per-request override", ErrPlacementInvalidInput)
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return err
	}
	if policy.Mode == "split" && !placementVectorWithin(Snapshot{GPUs: s.placement.cfg.GPUs()}, current.Request.Split, policy.GPUs) {
		return fmt.Errorf("%w: model has no compatible split vector for selected GPU UUIDs", ErrPlacementInvalidInput)
	}
	current.Policy = PlacementPolicy{Mode: policy.Mode, GPUs: append([]string(nil), policy.GPUs...)}
	s.placement.cfg.Models[model] = current
	return nil
}

func validateRuntimePolicy(policy PlacementPolicy, gpus []GPU) error {
	if policy.Mode == "instance" {
		if len(policy.GPUs) != 1 || policy.GPUs[0] == "" {
			return fmt.Errorf("%w: instance override requires one physical instance ID", ErrPlacementInvalidInput)
		}
		return nil
	}
	known := map[string]bool{}
	for _, gpu := range gpus {
		known[gpu.UUID] = true
	}
	seen := map[string]bool{}
	for _, uuid := range policy.GPUs {
		if !known[uuid] || seen[uuid] {
			return fmt.Errorf("%w: unknown or duplicate GPU UUID %q", ErrPlacementInvalidInput, uuid)
		}
		seen[uuid] = true
	}
	switch policy.Mode {
	case "auto":
		if len(policy.GPUs) != 0 {
			return fmt.Errorf("%w: auto policy does not take GPU UUIDs", ErrPlacementInvalidInput)
		}
	case "prefer", "force":
		if len(policy.GPUs) != 1 {
			return fmt.Errorf("%w: %s policy requires one GPU UUID", ErrPlacementInvalidInput, policy.Mode)
		}
	case "split":
		if len(policy.GPUs) < 2 {
			return fmt.Errorf("%w: split policy requires at least two GPU UUIDs", ErrPlacementInvalidInput)
		}
	default:
		return fmt.Errorf("%w: invalid placement policy mode %q", ErrPlacementInvalidInput, policy.Mode)
	}
	return nil
}

// ReassignPlacementRequest updates one not-yet-dispatched request in one
// scheduler turn. Its deadline and response channel remain unchanged.
func (s *FIFO) ReassignPlacementRequest(id string, revision uint64, model, mode string, gpus []string) (ManualRequestStatus, error) {
	if s.placement == nil {
		return ManualRequestStatus{}, ErrManualPlacementDisabled
	}
	var req HandlerReq
	queueIndex := -1
	var sourceSwap *activeSwap
	sourceWaiter := -1
	for i, queued := range s.queued {
		if queued.RequestID == id {
			req, queueIndex = queued, i
			break
		}
	}
	if queueIndex < 0 {
		for _, sw := range s.active {
			for i, waiter := range sw.waiters {
				if waiter.RequestID == id {
					req, sourceSwap, sourceWaiter = waiter, sw, i
					queueIndex = -2
					break
				}
			}
			if queueIndex == -2 {
				break
			}
		}
	}
	if queueIndex == -1 {
		if _, ok := s.placement.manualRequests[id]; ok {
			return ManualRequestStatus{}, ErrPlacementRequestDispatched
		}
		return ManualRequestStatus{}, ErrPlacementRequestNotFound
	}
	if req.Revision != revision {
		return ManualRequestStatus{}, ErrPlacementRevisionConflict
	}
	if model != req.Model {
		return ManualRequestStatus{}, ErrPlacementReassignModel
	}
	if mode == "" && len(gpus) != 0 {
		return ManualRequestStatus{}, fmt.Errorf("%w: GPU UUIDs require a placement mode", ErrPlacementInvalidInput)
	}
	if mode != "" {
		if err := validateRuntimePolicy(PlacementPolicy{Mode: mode, GPUs: gpus}, s.placement.cfg.GPUs()); err != nil {
			return ManualRequestStatus{}, err
		}
		if mode == "split" && len(s.placement.cfg.Models[model].Request.Split) == 0 {
			return ManualRequestStatus{}, fmt.Errorf("%w: model %q has no split vector", ErrPlacementInvalidInput, model)
		}
	}
	if sourceSwap != nil {
		sourceSwap.waiters = append(sourceSwap.waiters[:sourceWaiter], sourceSwap.waiters[sourceWaiter+1:]...)
	}
	req.Revision++
	req.PlacementMode, req.GPUUUIDs = mode, append([]string(nil), gpus...)
	s.updateManualRequest(req, "pending", strings.Join(gpus, ","), "operator reassigned before dispatch")
	if queueIndex >= 0 {
		s.queued[queueIndex] = req
	} else {
		s.enqueue(req)
	}
	status := ManualRequestStatus{ID: id, Revision: req.Revision, Model: req.Model, Client: req.Client, State: "pending", Reason: "operator reassigned before dispatch"}
	// Replanning occurs after the mutation, before another request event can run.
	s.drainQueuePlacement()
	return status, nil
}

// PreviewPlacementMove is read-only and reports the exact current and desired
// GPU sets. Applying movement is intentionally an explicit separate operation.
func (s *FIFO) PreviewPlacementMove(model string, target []string) (map[string]any, error) {
	if s.placement == nil {
		return nil, ErrManualPlacementDisabled
	}
	modelConfig, ok := s.placement.cfg.Models[model]
	if !ok {
		return nil, ErrModelNotFound
	}
	if len(target) == 0 {
		return nil, fmt.Errorf("%w: target GPU set is empty", ErrPlacementInvalidInput)
	}
	known := map[string]bool{}
	for _, gpu := range s.placement.cfg.GPUs() {
		known[gpu.UUID] = true
	}
	for _, uuid := range target {
		if !known[uuid] {
			return nil, fmt.Errorf("%w: unknown GPU UUID %q", ErrPlacementInvalidInput, uuid)
		}
	}
	mode := "force"
	if len(target) > 1 {
		mode = "split"
	}
	policy := PlacementPolicy{Mode: mode, GPUs: append([]string(nil), target...)}
	movePending := false
	if active, exists := s.placement.moves[model]; exists {
		activeGPUs := append([]string(nil), active.GPUs...)
		targetGPUs := append([]string(nil), policy.GPUs...)
		sort.Strings(activeGPUs)
		sort.Strings(targetGPUs)
		if active.Mode == policy.Mode && equalStrings(activeGPUs, targetGPUs) {
			movePending = true
		} else {
			return nil, fmt.Errorf("%w for model %q", ErrPlacementMoveConflict, model)
		}
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return nil, err
	}
	req := modelConfig.Request
	req.LogicalID = model
	if mode == "split" {
		if !placementVectorMatchesGPUSet(Snapshot{GPUs: s.placement.cfg.GPUs()}, req.Split, target) {
			return nil, fmt.Errorf("%w: model has no compatible split vector for target GPUs", ErrPlacementInvalidInput)
		}
		req.Single = 0
	} else if req.Single <= 0 {
		return nil, fmt.Errorf("%w: split model requires its complete GPU set", ErrPlacementInvalidInput)
	} else {
		req.Split = nil
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return nil, fmt.Errorf("%w: GPU inventory is unavailable", ErrPlacementInvalidInput)
	}
	kept := snapshot.Instances[:0]
	for _, instance := range snapshot.Instances {
		if instance.LogicalID != model {
			kept = append(kept, instance)
		}
	}
	snapshot.Instances = kept
	restrictSnapshotToGPUs(snapshot, target)
	plan := s.placement.planner.Plan(s.placement.cfg.Clock(), snapshot, req)
	if plan.Action == ActionReject && temporaryCapacityWouldFreePlacement(s.placement.planner, s.placement.cfg.Clock(), snapshot, req) {
		plan = Decision{Action: ActionWait, Reason: ReasonCompatibleSaturated, Detail: "target capacity is occupied by active inference"}
	}
	victims := make([]string, 0, len(plan.Victims))
	for _, victim := range plan.Victims {
		victims = append(victims, victim.LogicalID)
	}
	sort.Strings(victims)
	claimBlocked := false
	if s.placement.claim != nil && s.placement.claim.canonical != model {
		for _, uuid := range target {
			if s.placement.claim.need[uuid] > 0 {
				claimBlocked = true
			}
		}
	}
	current := []string{}
	for _, resident := range s.placement.residents {
		if resident.logicalID == model {
			for i, bytes := range resident.vector {
				if bytes > 0 {
					current = append(current, s.placement.gpuOrder[i])
				}
			}
		}
	}
	sort.Strings(current)
	targetCopy := append([]string(nil), target...)
	sort.Strings(targetCopy)
	return map[string]any{"model": model, "currentGPUs": current, "targetGPUs": targetCopy, "requiresReload": !equalStrings(current, targetCopy), "activeRequests": s.inFlight[model] + s.inFlight[ReplicaKey(model)], "planAction": plan.Action, "planReason": plan.Reason, "planDetail": plan.Detail, "victims": victims, "claimBlocked": claimBlocked, "movePending": movePending}, nil
}

// ApplyPlacementMove is the explicit reload action. It marks every current
// copy DRAINING, waits for its assigned inferences, then reloads on target GPUs.
func (s *FIFO) ApplyPlacementMove(model string, target []string) error {
	if s.placement == nil {
		return ErrManualPlacementDisabled
	}
	current, ok := s.placement.cfg.Models[model]
	if !ok {
		return ErrModelNotFound
	}
	mode := "force"
	if len(target) > 1 {
		mode = "split"
	}
	policy := PlacementPolicy{Mode: mode, GPUs: append([]string(nil), target...)}
	if active, exists := s.placement.moves[model]; exists {
		activeGPUs := append([]string(nil), active.GPUs...)
		targetGPUs := append([]string(nil), policy.GPUs...)
		sort.Strings(activeGPUs)
		sort.Strings(targetGPUs)
		if active.Mode == policy.Mode && equalStrings(activeGPUs, targetGPUs) {
			return nil
		}
		return fmt.Errorf("%w for model %q", ErrPlacementMoveConflict, model)
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return err
	}
	if mode == "split" && !placementVectorMatchesGPUSet(Snapshot{GPUs: s.placement.cfg.GPUs()}, current.Request.Split, target) {
		return fmt.Errorf("%w: model has no compatible split vector for target GPUs", ErrPlacementInvalidInput)
	}
	if mode == "force" && current.Request.Single <= 0 {
		return fmt.Errorf("%w: split model requires its complete GPU set", ErrPlacementInvalidInput)
	}
	currentGPUs := make([]string, 0, len(target))
	for _, resident := range s.placement.residents {
		if resident.logicalID != model {
			continue
		}
		for i, bytes := range resident.vector {
			if bytes > 0 {
				currentGPUs = append(currentGPUs, s.placement.gpuOrder[i])
			}
		}
	}
	sort.Strings(currentGPUs)
	targetGPUs := append([]string(nil), target...)
	sort.Strings(targetGPUs)
	if equalStrings(currentGPUs, targetGPUs) {
		return nil
	}
	preview, err := s.PreviewPlacementMove(model, target)
	if err != nil {
		return err
	}
	if preview["claimBlocked"] == true || preview["planAction"] == ActionReject {
		return fmt.Errorf("%w: %v", ErrPlacementMoveBlocked, preview["planDetail"])
	}
	if s.placement.claim != nil && s.placement.claim.canonical != model {
		for _, uuid := range target {
			if s.placement.claim.need[uuid] > 0 {
				return fmt.Errorf("%w: target GPU %s is reserved by another queued model", ErrPlacementMoveBlocked, uuid)
			}
		}
	}
	s.placement.moves[model] = policy
	now := s.placement.cfg.Clock()
	s.startPendingMoves(now)
	return nil
}

func (s *FIFO) CancelPlacementMove(model string) error {
	if s.placement == nil {
		return ErrManualPlacementDisabled
	}
	if _, ok := s.placement.cfg.Models[model]; !ok {
		return ErrModelNotFound
	}
	if _, ok := s.placement.moves[model]; !ok {
		return ErrPlacementMoveNotFound
	}
	policy := s.placement.moves[model]
	delete(s.placement.moves, model)
	if sw := s.active[model]; sw != nil && len(sw.waiters) == 0 && placementDecisionMatchesMove(s.placement, policy, sw.placement) {
		sw.cancel()
		s.placement.effects.StopProcesses(s.placement.stopTimeout(), []string{model})
		state, known := s.effects.ModelState(model)
		if known && stoppedProcess(state) {
			delete(s.active, model)
			delete(s.placement.residents, model)
			delete(s.placement.logicalByPhysical, model)
		}
	}
	for _, resident := range s.placement.residents {
		if resident.draining && resident.drainFor == model {
			resident.draining, resident.drainFor, resident.drainRetry = false, "", time.Time{}
		}
	}
	s.drainQueuePlacement()
	return nil
}

func equalStrings(a, b []string) bool {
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

func placementDecisionMatchesMove(p *placementState, policy PlacementPolicy, decision *Decision) bool {
	if p == nil || decision == nil || len(decision.Vector) != len(p.gpuOrder) {
		return false
	}
	var occupied []string
	for i, bytes := range decision.Vector {
		if bytes > 0 {
			occupied = append(occupied, p.gpuOrder[i])
		}
	}
	target := append([]string(nil), policy.GPUs...)
	sort.Strings(occupied)
	sort.Strings(target)
	return equalStrings(occupied, target)
}
