package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// prepareContextTransition waits for work using an incompatible process to
// finish, then replaces only those idle copies after proving the requested
// context has a feasible placement with their memory removed.
func (s *FIFO) prepareContextTransition(req HandlerReq, canonical string, now time.Time) (wait, handled bool) {
	if req.Respond == nil {
		return false, false
	}
	p := s.placement
	transition, ownsTransition := p.contextTransitions[canonical]
	if ownsTransition && transition.respond != req.Respond {
		return true, true
	}
	if req.ContextTokens <= 0 {
		return false, false
	}

	keys := make([]string, 0, 1)
	for key, resident := range p.residents {
		if resident.logicalID == canonical && resident.signature.Context != req.ContextTokens {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return false, false
	}
	if !ownsTransition {
		p.contextTransitions[canonical] = contextTransition{respond: req.Respond}
	}

	sort.Strings(keys)
	for _, key := range keys {
		resident := p.residents[key]
		if resident == nil {
			continue
		}
		if s.inFlight[key] > 0 || s.active[key] != nil || resident.committed {
			return true, true
		}
	}

	snapshot, ok := s.placementSnapshot()
	if !ok {
		return true, true
	}
	filtered := snapshot
	filtered.Instances = make([]Instance, 0, len(snapshot.Instances)-len(keys))
	remove := make(map[string]bool, len(keys))
	for _, key := range keys {
		remove[key] = true
	}
	for _, instance := range snapshot.Instances {
		if !remove[instance.Key] {
			filtered.Instances = append(filtered.Instances, instance)
		}
	}
	request := p.cfg.Models[canonical].Request
	request.LogicalID = canonical
	request.Signature.Context = req.ContextTokens
	decision := p.planner.PlanReplicas(now, filtered, request, p.cfg.Models[canonical].MaxReplicas)
	decision.Context = req.ContextTokens
	if decision.Action == ActionWait {
		return true, true
	}
	if decision.Action != ActionLoad && decision.Action != ActionReuse {
		s.failContextTransition(req, canonical, fmt.Errorf("%s: context %d has no viable placement: %s", s.name, req.ContextTokens, decision.Reason))
		return false, true
	}

	for _, key := range keys {
		state, known := s.effects.ModelState(key)
		if !known {
			if resident := p.residents[key]; resident != nil {
				resident.state = InstanceSaturated
			}
			s.failContextTransition(req, canonical, fmt.Errorf("%s: cannot verify incompatible resident %s before context reload", s.name, key))
			return false, true
		}
		if stoppedProcess(state) {
			continue
		}
		if state != process.StateReady {
			return true, true
		}
	}

	s.effects.StopProcesses(p.stopTimeout(), keys)
	allStopped := true
	stopped := make(map[string]bool, len(keys))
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
	s.reconcileResidents(now)
	if !allStopped {
		s.failContextTransition(req, canonical, fmt.Errorf("%s: could not stop every incompatible resident for context reload", s.name))
		return false, true
	}
	return false, false
}

func (s *FIFO) failContextTransition(req HandlerReq, canonical string, err error) {
	s.releaseContextTransition(req)
	s.releasePlacementClaim(req)
	s.forgetPlacementDeadline(req)
	s.release(canonical)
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
	delete(s.placement.contextTransitions, canonical)
	return true
}
