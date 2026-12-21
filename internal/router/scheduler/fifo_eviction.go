package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// defaultPlacementStopTimeout bounds the synchronous stop of eviction victims
// when PlacementConfig.StopTimeout is not set.
const defaultPlacementStopTimeout = 10 * time.Second

// stopTimeout is the bounded wait handed to Effects.StopProcesses.
func (p *placementState) stopTimeout() time.Duration {
	if p.cfg.StopTimeout > 0 {
		return p.cfg.StopTimeout
	}
	return defaultPlacementStopTimeout
}

// evictionLoad reports whether decision is a complete load plan whose exact
// victims must be stopped first. Both one-GPU and split vectors are accepted;
// the vector must be the model's full demand and match its GPU list.
func evictionLoad(decision Decision, model PlacementModel) bool {
	if decision.Action != ActionLoad || len(decision.Victims) == 0 || len(decision.Vector) == 0 {
		return false
	}
	switch decision.Reason {
	case ReasonEvictSingle:
		return len(decision.GPUs) == 1 && positiveVectorEntries(decision.Vector) == 1
	case ReasonEvictSplit:
		return model.Request.Split != nil &&
			len(decision.GPUs) >= 2 &&
			uniqueStrings(decision.GPUs) &&
			equalVector(decision.Vector, model.Request.Split) &&
			positiveVectorEntries(decision.Vector) == len(decision.GPUs)
	default:
		return false
	}
}

// applyPlacementEviction performs the two-stage claim of a single-GPU or split
// eviction plan on the serialized event loop. Stage one revalidates the exact
// planned victim keys against a fresh snapshot and a fresh plan before anything
// is stopped. Stage two stops those ready idle victim processes synchronously,
// verifies every stop through ModelState, reconciles the resident accounting
// and replans before any start. It returns true when the request must stay
// queued.
func (s *FIFO) applyPlacementEviction(req HandlerReq, canonical string, decision Decision, now time.Time) bool {
	p := s.placement
	if !evictionLoad(decision, p.cfg.Models[canonical]) {
		return true
	}
	// A second copy is never worth an eviction (D11: no automatic replica).
	if s.residentCount(canonical) > 0 {
		s.logger.Debugf("%s: not evicting for %s (a copy already exists)", s.name, canonical)
		return true
	}

	snapshot, ok := s.placementSnapshot()
	if !ok {
		return true
	}
	victims, ok := s.revalidatedVictims(snapshot, decision)
	if !ok {
		s.logger.Debugf("%s: not evicting for %s (planned victims are no longer eligible)", s.name, canonical)
		return true
	}

	// The advisory plan may be stale even when its victim keys still exist:
	// external pressure or a rival load can change the best plan. Recompute and
	// require the exact same plan before mutating anything.
	fresh, inventoryOK := s.placementPlanForRequest(req, canonical, now)
	if !inventoryOK || !sameEvictionPlan(decision, fresh) {
		s.logger.Debugf("%s: not evicting for %s (fresh plan differs)", s.name, canonical)
		return true
	}

	keys := make([]string, 0, len(victims))
	for _, victim := range victims {
		keys = append(keys, victim.Key)
	}
	sort.Strings(keys)

	s.logger.Debugf("%s: stopping eviction victims %v for %s", s.name, keys, canonical)
	if asyncStopper, ok := p.effects.(interface {
		StopProcessesAsync(time.Duration, []string, func())
	}); ok {
		p.pendingEvictions[req.Respond] = true
		for _, key := range keys {
			p.stoppingVictims[key] = true
		}
		asyncStopper.StopProcessesAsync(p.stopTimeout(), keys, func() {
			s.onPlacementEvictionStopped(req, canonical, keys, now, s.queuedPlacementRequestExists(req))
		})
		return true
	}
	s.effects.StopProcesses(p.stopTimeout(), keys)
	return s.finishPlacementEvictionStop(req, canonical, keys, now, true)
}

func (s *FIFO) onPlacementEvictionStopped(req HandlerReq, canonical string, keys []string, now time.Time, queued bool) {
	delete(s.placement.pendingEvictions, req.Respond)
	for _, key := range keys {
		delete(s.placement.stoppingVictims, key)
	}
	stayQueued := s.finishPlacementEvictionStop(req, canonical, keys, now, queued)
	if !stayQueued {
		s.removeQueuedPlacementRequest(req)
		s.releasePlacementClaim(req)
		s.releaseContextTransition(req)
	} else if !s.queuedPlacementRequestExists(req) {
		s.enqueue(req)
	}
	s.drainQueuePlacement()
}

func (s *FIFO) finishPlacementEvictionStop(req HandlerReq, canonical string, keys []string, now time.Time, continueRequest bool) bool {
	p := s.placement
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
		// No reuse until the process is confirmed stopped: a saturated resident
		// is neither reusable nor evictable, and stays VRAM-accounted.
		if resident := p.residents[key]; resident != nil {
			resident.state = InstanceSaturated
		}
	}
	s.reconcileResidents(now)

	if !continueRequest {
		return false
	}
	if !allStopped {
		s.logger.Debugf("%s: eviction victims %v for %s did not stop", s.name, keys, canonical)
		err := fmt.Errorf("%s: could not stop eviction victims for %s", s.name, canonical)
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		s.updateManualRequest(req, "error", "", err.Error())
		s.effects.GrantError(req, err)
		return false
	}

	if reqCancelled(req) {
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		s.updateManualRequest(req, "cancelled", "", "client cancelled during placement eviction")
		return false
	}
	if s.expiredPlacementWaiter(req, p.cfg.Clock()) {
		s.releasePlacementClaim(req)
		return false
	}
	if p.unaccounted {
		s.armPlacementRetry(p.cfg.Clock())
		return true
	}

	fresh, inventoryOK := s.placementPlanForRequest(req, canonical, now)
	if !inventoryOK {
		s.armPlacementRetry(p.cfg.Clock())
		return true
	}
	return s.startAfterPlacementEviction(req, canonical, fresh, now)
}

func (s *FIFO) queuedPlacementRequestExists(req HandlerReq) bool {
	for _, queued := range s.queued {
		if queued.Respond == req.Respond {
			return true
		}
	}
	return false
}

func (s *FIFO) removeQueuedPlacementRequest(req HandlerReq) {
	for i, queued := range s.queued {
		if queued.Respond == req.Respond {
			s.queued = append(s.queued[:i], s.queued[i+1:]...)
			return
		}
	}
}

// revalidatedVictims resolves every exact victim key from the plan against the
// fresh snapshot. An unknown key is never guessed, and active, protected,
// committed or non-ready instances are rejected as a whole plan.
func (s *FIFO) revalidatedVictims(snapshot Snapshot, decision Decision) ([]Instance, bool) {
	byKey := make(map[string]Instance, len(snapshot.Instances))
	for _, inst := range snapshot.Instances {
		byKey[inst.Key] = inst
	}
	victims := make([]Instance, 0, len(decision.Victims))
	seen := make(map[string]bool, len(decision.Victims))
	for _, planned := range decision.Victims {
		if planned.Instance == "" || seen[planned.Instance] {
			return nil, false
		}
		seen[planned.Instance] = true
		inst, ok := byKey[planned.Instance]
		if !ok {
			return nil, false
		}
		if inst.State != InstanceReady || inst.Active != 0 || inst.Protected || inst.Committed {
			return nil, false
		}
		if !equalVector(inst.Vector, planned.Vector) {
			return nil, false
		}
		if s.placementVictimizes(inst.Key) {
			return nil, false
		}
		state, known := s.effects.ModelState(inst.Key)
		if !known || state != process.StateReady {
			return nil, false
		}
		victims = append(victims, inst)
	}
	return victims, len(victims) > 0
}

// sameEvictionPlan reports whether two decisions commit to the same eviction
// load: the same eviction reason, the same complete memory vector, the same GPU
// UUIDs in the same order, and the same exact victims (instance, logical
// identity and full vector). It applies to single-GPU and split plans alike.
func sameEvictionPlan(a, b Decision) bool {
	if a.Action != ActionLoad || b.Action != ActionLoad {
		return false
	}
	if a.Reason != b.Reason || !isEvictionReason(a.Reason) {
		return false
	}
	if a.Context != b.Context {
		return false
	}
	if len(a.Victims) == 0 || len(a.Vector) == 0 || !equalVector(a.Vector, b.Vector) {
		return false
	}
	if len(a.GPUs) != len(b.GPUs) {
		return false
	}
	for i := range a.GPUs {
		if a.GPUs[i] != b.GPUs[i] {
			return false
		}
	}
	return sameVictims(a.Victims, b.Victims)
}

func isEvictionReason(reason Reason) bool {
	return reason == ReasonEvictSingle || reason == ReasonEvictSplit
}

func sameVictims(a, b []Victim) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	byInstance := make(map[string]Victim, len(a))
	for _, victim := range a {
		if victim.Instance == "" {
			return false
		}
		if _, duplicate := byInstance[victim.Instance]; duplicate {
			return false
		}
		byInstance[victim.Instance] = victim
	}
	seen := make(map[string]bool, len(b))
	for _, victim := range b {
		if victim.Instance == "" || seen[victim.Instance] {
			return false
		}
		seen[victim.Instance] = true
		other, ok := byInstance[victim.Instance]
		if !ok {
			return false
		}
		if other.LogicalID != victim.LogicalID || !equalVector(other.Vector, victim.Vector) {
			return false
		}
	}
	return true
}

// startAfterPlacementEviction acts on the plan recomputed after the victims
// stopped. Only a complete direct load or a reuse can start; anything else
// stays queued so the next drain replans instead of spinning here.
func (s *FIFO) startAfterPlacementEviction(req HandlerReq, canonical string, decision Decision, now time.Time) bool {
	if s.expiredPlacementWaiter(req, s.placement.cfg.Clock()) {
		s.releasePlacementClaim(req)
		return false
	}
	model := s.placement.cfg.Models[canonical]
	switch decision.Action {
	case ActionLoad:
		if directSingleLoad(decision) {
			physical := s.replicaKeyForLoad(canonical)
			if physical == "" {
				return true
			}
			s.startPlacementLoad(req, canonical, physical, decision, now)
			return false
		}
		if directSplitLoad(decision, model) {
			if _, loading := s.active[canonical]; loading || s.residentCount(canonical) > 0 {
				return true
			}
			s.startPlacementLoad(req, canonical, canonical, decision, now)
			return false
		}
		s.logger.Debugf("%s: queuing %s after eviction (%s)", s.name, canonical, decision.Reason)
		return true
	case ActionReuse:
		physical := decision.Instance
		if physical == "" {
			physical = canonical
		}
		if s.placementVictimizes(physical) {
			return true
		}
		if _, ok := s.placement.residents[physical]; !ok {
			return true
		}
		if s.inFlight[physical] >= s.limit(canonical) {
			return true
		}
		s.grantPhysical(req, physical, canonical)
		return false
	case ActionReject:
		err := fmt.Errorf("%s: placement rejected for %s after eviction: %s: %s", s.name, canonical, decision.Reason, decision.Detail)
		s.forgetPlacementDeadline(req)
		s.release(canonical)
		s.updateManualRequest(req, "error", "", err.Error())
		s.effects.GrantError(req, err)
		return false
	default:
		return true
	}
}
