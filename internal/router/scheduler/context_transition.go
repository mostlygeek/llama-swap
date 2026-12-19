package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// prepareContextTransition uses the same drain/reload path for context
// changes and strict force/split placement changes.
func (s *FIFO) prepareContextTransition(req HandlerReq, canonical string, now time.Time) (wait, handled bool) {
	if req.Respond == nil || s.placement == nil {
		return false, false
	}
	p := s.placement
	transition, ownsTransition := p.contextTransitions[canonical]
	if ownsTransition && transition.respond != req.Respond {
		if !s.queuedBeforeTransitionOwner(req, transition.respond) {
			return true, true
		}
		snapshot, ok := s.placementSnapshot()
		if !ok {
			return true, true
		}
		decision, _ := s.placementPlanForRequestSnapshot(req, canonical, now, snapshot)
		if decision.Action == ActionReuse || (isCompatibleWait(decision) && s.compatibleTransitionResident(req, canonical, snapshot, decision.Instance)) {
			return false, false
		}
		return true, true
	}
	keys := s.incompatiblePlacementResidents(req, canonical)
	if len(keys) == 0 {
		if ownsTransition {
			s.releaseContextTransition(req)
		}
		return false, false
	}
	for otherModel, otherTransition := range p.contextTransitions {
		if otherModel != canonical && otherTransition.respond != req.Respond {
			return true, true
		}
	}

	model := p.cfg.Models[canonical]
	snapshot, ok := s.placementSnapshot()
	if !ok {
		s.markContextTransition(req, canonical, keys)
		return true, true
	}

	// Keep an incompatible source charged while checking whether the configured
	// replica policy can satisfy this request without a move.
	candidate, _ := s.placementPlanForRequestSnapshot(req, canonical, now, snapshot)
	if (candidate.Action == ActionReuse || isCompatibleWait(candidate)) && s.compatibleTransitionResident(req, canonical, snapshot, candidate.Instance) {
		if ownsTransition {
			s.releaseContextTransition(req)
		}
		return false, false
	}
	if model.MaxReplicas == 2 && s.residentCount(canonical) < 2 &&
		s.replicaAdmissionAllowed(canonical, s.placementQueueDemand(canonical, &req)) &&
		candidate.Action == ActionLoad && candidate.Reason == ReasonDirectSingle &&
		s.validReplicaLoad(req, canonical, candidate, snapshot) {
		if ownsTransition {
			s.releaseContextTransition(req)
		}
		return false, false
	}

	remove := make(map[string]bool, len(keys))
	for _, key := range keys {
		remove[key] = true
	}
	filtered := cloneManualPlacementSnapshot(snapshot)
	filtered.Instances = filtered.Instances[:0]
	for _, instance := range snapshot.Instances {
		if !remove[instance.Key] {
			filtered.Instances = append(filtered.Instances, instance)
		}
	}
	decision, inventoryOK := s.planPlacementRequestSnapshot(req, canonical, now, filtered, false)
	if (decision.Action == ActionReuse || isCompatibleWait(decision)) && s.compatibleTransitionResident(req, canonical, filtered, decision.Instance) {
		if ownsTransition {
			s.releaseContextTransition(req)
		}
		return false, false
	}
	if decision.Action == ActionReject {
		simulated := cloneManualPlacementSnapshot(snapshot)
		kept := simulated.Instances[:0]
		for _, instance := range simulated.Instances {
			configuredProtected := instance.ConfiguredProtected || (instance.Protected && !instance.Transitioning)
			if configuredProtected {
				kept = append(kept, instance)
			}
		}
		simulated.Instances = kept
		temporaryDecision, temporaryInventoryOK := s.planPlacementRequestSnapshot(req, canonical, now, simulated, false)
		if temporaryInventoryOK && temporaryDecision.Action != ActionReject {
			s.markContextTransition(req, canonical, keys)
			return true, true
		}
		if decision.Reason == ReasonInvalidInput {
			s.failContextTransition(req, canonical, PlacementDecisionError{Model: canonical, Reason: decision.Reason, Detail: decision.Detail})
		} else {
			s.failContextTransition(req, canonical, fmt.Errorf("%s: requested placement for %s has no viable destination: %s", s.name, canonical, decision.Detail))
		}
		return false, true
	}
	if !inventoryOK || decision.Action == ActionWait || s.placementClaimBlocks(req, decision) {
		s.markContextTransition(req, canonical, keys)
		return true, true
	}
	if decision.Action != ActionLoad {
		s.markContextTransition(req, canonical, keys)
		return true, true
	}
	s.markContextTransition(req, canonical, keys)

	for _, key := range keys {
		resident := p.residents[key]
		if resident == nil {
			continue
		}
		if s.inFlight[key] > 0 || s.active[key] != nil || resident.committed {
			return true, true
		}
	}
	for _, key := range keys {
		state, known := s.effects.ModelState(key)
		if !known {
			if resident := p.residents[key]; resident != nil {
				resident.state = InstanceSaturated
			}
			s.failContextTransition(req, canonical, fmt.Errorf("%s: cannot verify incompatible resident %s before placement transition", s.name, key))
			return false, true
		}
		if stoppedProcess(state) {
			continue
		}
		if state != process.StateReady {
			return true, true
		}
	}

	if s.expiredPlacementWaiter(req, now) {
		return false, true
	}
	stopTimeout := p.stopTimeout()
	if deadline, ok := s.placementDeadlineFor(req); ok {
		remaining := deadline.at.Sub(now)
		if remaining < stopTimeout {
			stopTimeout = remaining
		}
	}
	s.effects.StopProcesses(stopTimeout, keys)
	stopped := make(map[string]bool, len(keys))
	allStopped := true
	for _, key := range keys {
		state, known := s.effects.ModelState(key)
		if known && stoppedProcess(state) {
			stopped[key] = true
			continue
		}
		allStopped = false
	}
	for _, key := range keys {
		if stopped[key] {
			delete(p.residents, key)
			if s.inFlight[key] == 0 {
				delete(p.logicalByPhysical, key)
			}
			continue
		}
		if resident := p.residents[key]; resident != nil {
			resident.state = InstanceSaturated
		}
	}
	s.reconcileResidents(p.cfg.Clock())
	if s.expiredPlacementWaiter(req, p.cfg.Clock()) {
		return false, true
	}
	if !allStopped {
		s.failContextTransition(req, canonical, fmt.Errorf("%s: could not stop every incompatible resident for placement transition", s.name))
		return false, true
	}
	s.releaseContextTransition(req)
	return false, false
}

func (s *FIFO) queuedBeforeTransitionOwner(req HandlerReq, owner chan HandlerResp) bool {
	requestAppeared := false
	for _, queued := range s.queued {
		if queued.Respond == req.Respond {
			requestAppeared = true
		}
		if queued.Respond == owner {
			return requestAppeared
		}
	}
	return false
}

func isCompatibleWait(decision Decision) bool {
	return decision.Action == ActionWait && (decision.Reason == ReasonCompatibleCommitted ||
		decision.Reason == ReasonCompatibleLoading || decision.Reason == ReasonCompatibleSaturated)
}

func (s *FIFO) compatibleTransitionResident(req HandlerReq, canonical string, snapshot Snapshot, key string) bool {
	model := s.placement.cfg.Models[canonical]
	request := model.Request
	request.LogicalID = canonical
	if req.ContextTokens > 0 {
		request.Signature.Context = req.ContextTokens
	}
	policy := effectivePlacementPolicy(req, model)
	for _, instance := range snapshot.Instances {
		if instance.Key != key || instance.LogicalID != canonical || instance.Signature != request.Signature {
			continue
		}
		resident := &placementResident{vector: instance.Vector}
		return residentFitsPolicy(resident, s.placement.gpuOrder, policy, request)
	}
	return false
}

func effectivePlacementPolicy(req HandlerReq, model PlacementModel) PlacementPolicy {
	policy := model.Policy
	if req.PlacementMode != "" {
		policy = PlacementPolicy{Mode: req.PlacementMode, GPUs: req.GPUUUIDs}
	}
	return policy
}

func (s *FIFO) incompatiblePlacementResidents(req HandlerReq, canonical string) []string {
	model := s.placement.cfg.Models[canonical]
	policy := effectivePlacementPolicy(req, model)
	if policy.Mode == "instance" {
		return nil
	}
	request := model.Request
	if req.ContextTokens > 0 {
		request.Signature.Context = req.ContextTokens
	}
	strict := policy.Mode == "force" || policy.Mode == "split"
	var keys []string
	for key, resident := range s.placement.residents {
		if resident.logicalID != canonical || resident.protected {
			continue
		}
		incompatible := resident.signature.Context != request.Signature.Context
		if !incompatible && strict {
			incompatible = !residentFitsPolicy(resident, s.placement.gpuOrder, policy, request)
		}
		if incompatible {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func residentFitsPolicy(resident *placementResident, gpuOrder []string, policy PlacementPolicy, request Request) bool {
	switch policy.Mode {
	case "force":
		if len(policy.GPUs) != 1 || len(resident.vector) != len(gpuOrder) || positiveVectorEntries(resident.vector) != 1 {
			return false
		}
		for i, bytes := range resident.vector {
			if bytes > 0 {
				return gpuOrder[i] == policy.GPUs[0]
			}
		}
		return false
	case "split":
		return equalVector(resident.vector, request.Split)
	default:
		return true
	}
}

func (s *FIFO) markContextTransition(req HandlerReq, canonical string, keys []string) {
	p := s.placement
	transition, owns := p.contextTransitions[canonical]
	if !owns {
		transition.respond = req.Respond
	}
	for _, key := range transition.residents {
		if resident := p.residents[key]; resident != nil {
			resident.transitioning = false
		}
	}
	transition.residents = append(transition.residents[:0], keys...)
	p.contextTransitions[canonical] = transition
	for _, key := range keys {
		if resident := p.residents[key]; resident != nil {
			resident.transitioning = true
		}
	}
}

func (s *FIFO) failContextTransition(req HandlerReq, canonical string, err error) {
	s.releaseContextTransition(req)
	s.releasePlacementClaim(req)
	s.forgetPlacementDeadline(req)
	s.release(canonical)
	s.updateManualRequest(req, "error", "", err.Error())
	s.effects.GrantError(req, err)
}

func (s *FIFO) releaseContextTransition(req HandlerReq) bool {
	if s.placement == nil || req.Respond == nil {
		return false
	}
	canonical := s.placement.canonical(req.Model)
	transition, ok := s.placement.contextTransitions[canonical]
	if !ok || transition.respond != req.Respond {
		return false
	}
	for _, key := range transition.residents {
		if resident := s.placement.residents[key]; resident != nil {
			resident.transitioning = false
		}
	}
	delete(s.placement.contextTransitions, canonical)
	return true
}
