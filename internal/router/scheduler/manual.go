package scheduler

import (
	"fmt"
	"sort"
	"strings"
)

// ManualGPUStatus exposes scheduler-accounted capacity without leaking prompts.
type ManualGPUStatus struct {
	UUID      string   `json:"uuid"`
	Capacity  int64    `json:"capacityBytes"`
	Used      *int64   `json:"usedBytes"`
	Reserved  *int64   `json:"reservedBytes"`
	Effective *int64   `json:"effectiveBytes"`
	Load      *float64 `json:"loadPercent"`
	Fresh     bool     `json:"fresh"`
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
	GPUs      []ManualGPUStatus      `json:"gpus"`
	Instances []ManualInstanceStatus `json:"instances"`
	Requests  []ManualRequestStatus  `json:"requests"`
	Moves     []ManualMoveStatus     `json:"moves"`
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
	out := ManualPlacementStatus{}
	now := s.placement.cfg.Clock()
	for i, gpu := range snapshot.GPUs {
		status := ManualGPUStatus{UUID: gpu.UUID, Capacity: gpu.Capacity}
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
		out.Instances = append(out.Instances, ManualInstanceStatus{Model: inst.LogicalID, ID: inst.Key, Role: role, State: inst.State, Active: inst.Active, Slots: s.limit(inst.LogicalID), GPUs: gpus, Draining: inst.Draining})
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
		state := "draining"
		for _, resident := range s.placement.residents {
			if resident.logicalID == model && resident.state == InstanceLoading {
				state = "loading"
				break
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
	status.ID, status.Revision, status.Model, status.Client = req.RequestID, req.Revision, req.Model, req.Client
	status.State, status.Destination, status.Reason = state, destination, reason
	s.placement.manualRequests[req.RequestID] = status
}

func (s *FIFO) pruneManualRequestHistory() {
	const maxHistory = 2048
	if len(s.placement.manualRequests) <= maxHistory {
		return
	}
	kept := s.placement.manualRequestOrder[:0]
	for _, id := range s.placement.manualRequestOrder {
		status := s.placement.manualRequests[id]
		terminal := status.State == "completed" || status.State == "cancelled" || status.State == "error"
		if len(s.placement.manualRequests) > maxHistory && terminal {
			delete(s.placement.manualRequests, id)
			continue
		}
		kept = append(kept, id)
	}
	s.placement.manualRequestOrder = kept
}

// UpdatePlacementPolicy changes only future scheduler decisions. It does not
// move or stop an existing process.
func (s *FIFO) UpdatePlacementPolicy(model string, policy PlacementPolicy) error {
	if s.placement == nil {
		return fmt.Errorf("manual placement is not enabled")
	}
	current, ok := s.placement.cfg.Models[model]
	if !ok {
		return ErrModelNotFound
	}
	if policy.Mode == "instance" {
		return fmt.Errorf("instance is a per-request override, not a persistent policy")
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return err
	}
	if policy.Mode == "split" && !placementVectorWithin(Snapshot{GPUs: s.placement.cfg.GPUs()}, current.Request.Split, policy.GPUs) {
		return fmt.Errorf("model has no compatible split vector for selected GPU UUIDs")
	}
	current.Policy = PlacementPolicy{Mode: policy.Mode, GPUs: append([]string(nil), policy.GPUs...)}
	s.placement.cfg.Models[model] = current
	return nil
}

func validateRuntimePolicy(policy PlacementPolicy, gpus []GPU) error {
	if policy.Mode == "instance" {
		if len(policy.GPUs) != 1 || policy.GPUs[0] == "" {
			return fmt.Errorf("instance override requires one physical instance ID")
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
			return fmt.Errorf("unknown or duplicate GPU UUID %q", uuid)
		}
		seen[uuid] = true
	}
	switch policy.Mode {
	case "auto":
		if len(policy.GPUs) != 0 {
			return fmt.Errorf("auto policy does not take GPU UUIDs")
		}
	case "prefer", "force":
		if len(policy.GPUs) != 1 {
			return fmt.Errorf("%s policy requires one GPU UUID", policy.Mode)
		}
	case "split":
		if len(policy.GPUs) < 2 {
			return fmt.Errorf("split policy requires at least two GPU UUIDs")
		}
	default:
		return fmt.Errorf("invalid placement policy mode %q", policy.Mode)
	}
	return nil
}

// ReassignPlacementRequest updates one not-yet-dispatched request in one
// scheduler turn. Its deadline and response channel remain unchanged.
func (s *FIFO) ReassignPlacementRequest(id string, revision uint64, model, mode string, gpus []string) (ManualRequestStatus, error) {
	if s.placement == nil {
		return ManualRequestStatus{}, fmt.Errorf("manual placement is not enabled")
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
			return ManualRequestStatus{}, fmt.Errorf("request already dispatched")
		}
		return ManualRequestStatus{}, fmt.Errorf("request not found")
	}
	if req.Revision != revision {
		return ManualRequestStatus{}, fmt.Errorf("stale request revision")
	}
	newCanonical := s.placement.canonical(model)
	if newCanonical == "" {
		return ManualRequestStatus{}, ErrModelNotFound
	}
	if mode != "" {
		if err := validateRuntimePolicy(PlacementPolicy{Mode: mode, GPUs: gpus}, s.placement.cfg.GPUs()); err != nil {
			return ManualRequestStatus{}, err
		}
	}
	oldCanonical := s.placement.canonical(req.Model)
	if oldCanonical != newCanonical {
		if s.reserved[newCanonical] >= s.logicalLimit(newCanonical) {
			return ManualRequestStatus{}, fmt.Errorf("new model admission limit reached")
		}
	}
	if sourceSwap != nil {
		sourceSwap.waiters = append(sourceSwap.waiters[:sourceWaiter], sourceSwap.waiters[sourceWaiter+1:]...)
	}
	if oldCanonical != newCanonical {
		s.release(oldCanonical)
		s.reserved[newCanonical]++
	}
	req.Model, req.Revision = model, req.Revision+1
	req.PlacementMode, req.GPUUUIDs = mode, append([]string(nil), gpus...)
	s.updateManualRequest(req, "pending", strings.Join(gpus, ","), "operator reassigned before dispatch")
	if queueIndex >= 0 {
		s.queued[queueIndex] = req
	} else {
		s.queued = append(s.queued, req)
		sort.SliceStable(s.queued, func(i, j int) bool {
			a, b := s.queued[i].Sequence, s.queued[j].Sequence
			if a == 0 || b == 0 {
				return false
			}
			return a < b
		})
	}
	status := ManualRequestStatus{ID: id, Revision: req.Revision, Model: model, Client: req.Client, State: "pending", Reason: "operator reassigned before dispatch"}
	// Replanning occurs after the mutation, before another request event can run.
	s.drainQueuePlacement()
	return status, nil
}

// PreviewPlacementMove is read-only and reports the exact current and desired
// GPU sets. Applying movement is intentionally an explicit separate operation.
func (s *FIFO) PreviewPlacementMove(model string, target []string) (map[string]any, error) {
	if s.placement == nil {
		return nil, fmt.Errorf("manual placement is not enabled")
	}
	modelConfig, ok := s.placement.cfg.Models[model]
	if !ok {
		return nil, ErrModelNotFound
	}
	if len(target) == 0 {
		return nil, fmt.Errorf("target GPU set is empty")
	}
	known := map[string]bool{}
	for _, gpu := range s.placement.cfg.GPUs() {
		known[gpu.UUID] = true
	}
	for _, uuid := range target {
		if !known[uuid] {
			return nil, fmt.Errorf("unknown GPU UUID %q", uuid)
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
			return nil, fmt.Errorf("a different move is already pending for model %q", model)
		}
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return nil, err
	}
	req := modelConfig.Request
	req.LogicalID = model
	if mode == "split" {
		if !placementVectorWithin(Snapshot{GPUs: s.placement.cfg.GPUs()}, req.Split, target) {
			return nil, fmt.Errorf("model has no compatible split vector for target GPUs")
		}
		req.Single = 0
	} else if req.Single <= 0 {
		return nil, fmt.Errorf("split model requires its complete GPU set")
	} else {
		req.Split = nil
	}
	snapshot, ok := s.placementSnapshot()
	if !ok {
		return nil, fmt.Errorf("GPU inventory is unavailable")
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
	planAction, planReason, planDetail := plan.Action, plan.Reason, plan.Detail
	if movePending {
		planAction, planReason, planDetail = "move_pending", "move already pending", "the confirmed move is still draining or loading"
	}
	return map[string]any{"model": model, "currentGPUs": current, "targetGPUs": targetCopy, "requiresReload": !equalStrings(current, targetCopy), "activeRequests": s.inFlight[model] + s.inFlight[ReplicaKey(model)], "planAction": planAction, "planReason": planReason, "planDetail": planDetail, "victims": victims, "claimBlocked": claimBlocked}, nil
}

// ApplyPlacementMove is the explicit reload action. It marks every current
// copy DRAINING, waits for its assigned inferences, then reloads on target GPUs.
func (s *FIFO) ApplyPlacementMove(model string, target []string) error {
	if s.placement == nil {
		return fmt.Errorf("manual placement is not enabled")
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
		return fmt.Errorf("a different move is already pending for model %q", model)
	}
	if err := validateRuntimePolicy(policy, s.placement.cfg.GPUs()); err != nil {
		return err
	}
	if mode == "split" && !placementVectorWithin(Snapshot{GPUs: s.placement.cfg.GPUs()}, current.Request.Split, target) {
		return fmt.Errorf("model has no compatible split vector for target GPUs")
	}
	if mode == "force" && current.Request.Single <= 0 {
		return fmt.Errorf("split model requires its complete GPU set")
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
		current.Policy = policy
		s.placement.cfg.Models[model] = current
		return nil
	}
	if s.placement.claim != nil && s.placement.claim.canonical != model {
		for _, uuid := range target {
			if s.placement.claim.need[uuid] > 0 {
				return fmt.Errorf("target GPU %s is reserved by another queued model", uuid)
			}
		}
	}
	current.Policy = policy
	s.placement.cfg.Models[model] = current
	s.placement.moves[model] = policy
	for _, resident := range s.placement.residents {
		if resident.logicalID == model {
			resident.draining = true
			resident.drainFor = model
		}
	}
	now := s.placement.cfg.Clock()
	s.reconcileReplicaDrains(now)
	s.startPendingMoves(now)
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
