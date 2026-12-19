package scheduler

import (
	"math"
	"time"
)

// PlanReplicas extends Plan with an opt-in second replica of one logical model.
// maxReplicas 0 or 1 delegates to Plan unchanged. maxReplicas 2 allows at most
// two instances (ready, loading or committed) of the same compatible process:
// the first load is exactly Plan's, a loading instance coalesces the request,
// and a second replica starts only for a single-GPU instance already serving at
// least one request when another GPU is empty, inactive and fits it directly.
// Replication never evicts and never duplicates a split or mismatched process.
func (p PhysicalPlanner) PlanReplicas(now time.Time, snapshot Snapshot, req Request, maxReplicas int) Decision {
	if maxReplicas < 0 {
		return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "maxReplicas must not be negative"}
	}
	if maxReplicas <= 1 {
		return p.Plan(now, snapshot, req)
	}
	if maxReplicas != 2 {
		return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: "maxReplicas must be 0, 1, or 2"}
	}

	if detail := validatePlacementInput(snapshot, req); detail != "" {
		return Decision{Action: ActionReject, Reason: ReasonInvalidInput, Detail: detail}
	}

	_, avail := placementResources(snapshot)
	if decision, ok := negativeAvailabilityDecision(snapshot, avail, req); ok {
		return decision
	}

	if detail := conflictingSignature(snapshot, req); detail != "" {
		return Decision{Action: ActionReject, Reason: ReasonContextMismatch, Detail: detail}
	}

	compatible := compatibleInstances(snapshot, req)
	if len(compatible) == 0 {
		return p.Plan(now, snapshot, req)
	}

	if inst, ok := bestServingReady(snapshot, compatible); ok {
		if inst.Active == 0 {
			return Decision{Action: ActionReuse, Reason: ReasonCompatibleReady, Instance: inst.Key}
		}
		if _, loading := firstLoadingInstance(compatible); loading {
			return Decision{Action: ActionReuse, Reason: ReasonCompatibleReady, Instance: inst.Key}
		}
	}
	if inst, ok := firstCommittedInstance(compatible); ok {
		return Decision{Action: ActionWait, Reason: ReasonCompatibleCommitted, Instance: inst.Key}
	}
	if inst, ok := firstLoadingInstance(compatible); ok {
		return Decision{Action: ActionWait, Reason: ReasonCompatibleLoading, Instance: inst.Key}
	}

	if len(compatible) >= 2 {
		return serveOrWait(snapshot, compatible)
	}

	inst := compatible[0]
	if inst.Active > 0 && replicaEligible(inst, req) {
		if gpu, ok := emptyInactiveGPUForReplica(snapshot, avail, req); ok {
			vector := make([]int64, len(snapshot.GPUs))
			vector[gpu] = req.Single
			return loadDecision(snapshot, vector, []int{gpu}, nil, nil, ReasonDirectSingle)
		}
	}

	return serveOrWait(snapshot, compatible)
}

func compatibleInstances(snapshot Snapshot, req Request) []Instance {
	var compatible []Instance
	for _, inst := range snapshot.Instances {
		if inst.LogicalID == req.LogicalID && inst.Signature == req.Signature {
			compatible = append(compatible, inst)
		}
	}
	return compatible
}

// instanceRank is the lowest configured GPU rank occupied by an instance. It
// follows GPU.Rank rather than the snapshot slice order.
func instanceRank(snapshot Snapshot, inst Instance) int {
	rank := math.MaxInt
	for gi, bytes := range inst.Vector {
		if bytes > 0 && snapshot.GPUs[gi].Rank < rank {
			rank = snapshot.GPUs[gi].Rank
		}
	}
	return rank
}

func firstCommittedInstance(compatible []Instance) (Instance, bool) {
	for _, inst := range compatible {
		if inst.Committed {
			return inst, true
		}
	}
	return Instance{}, false
}

// firstLoadingInstance includes committed loads: an active start is both
// loading and committed, and a ready instance can still serve while it loads.
// Callers that must report the committed wait reason check commitment first.
func firstLoadingInstance(compatible []Instance) (Instance, bool) {
	for _, inst := range compatible {
		if inst.State == InstanceLoading {
			return inst, true
		}
	}
	return Instance{}, false
}

// serveOrWait reuses the ready instance with the fewest active requests, or
// waits on the most suitable instance when every compatible process is busy.
func serveOrWait(snapshot Snapshot, compatible []Instance) Decision {
	if inst, ok := bestServingReady(snapshot, compatible); ok {
		return Decision{Action: ActionReuse, Reason: ReasonCompatibleReady, Instance: inst.Key}
	}

	inst := bestWaitingInstance(snapshot, compatible)
	reason := ReasonCompatibleSaturated
	if inst.State == InstanceLoading {
		reason = ReasonCompatibleLoading
	}
	if inst.Committed {
		reason = ReasonCompatibleCommitted
	}
	return Decision{Action: ActionWait, Reason: reason, Instance: inst.Key}
}

func bestServingReady(snapshot Snapshot, compatible []Instance) (Instance, bool) {
	var best Instance
	found := false
	for _, inst := range compatible {
		if inst.State != InstanceReady || inst.Committed {
			continue
		}
		if !found || betterServingInstance(snapshot, inst, best) {
			best = inst
			found = true
		}
	}
	return best, found
}

func betterServingInstance(snapshot Snapshot, a, b Instance) bool {
	if a.Active != b.Active {
		return a.Active < b.Active
	}
	if ra, rb := instanceRank(snapshot, a), instanceRank(snapshot, b); ra != rb {
		return ra < rb
	}
	return a.Key < b.Key
}

func bestWaitingInstance(snapshot Snapshot, compatible []Instance) Instance {
	best := compatible[0]
	for _, inst := range compatible[1:] {
		if betterWaitingInstance(snapshot, inst, best) {
			best = inst
		}
	}
	return best
}

func betterWaitingInstance(snapshot Snapshot, a, b Instance) bool {
	if (a.State == InstanceReady) != (b.State == InstanceReady) {
		return a.State == InstanceReady
	}
	if a.Active != b.Active {
		return a.Active < b.Active
	}
	if ra, rb := instanceRank(snapshot, a), instanceRank(snapshot, b); ra != rb {
		return ra < rb
	}
	return a.Key < b.Key
}

// replicaEligible allows a second copy only of a single-GPU process and only
// when the request has a positive single-GPU demand. Split is an optional
// fallback, so its presence does not forbid replication when Single is set;
// a distributed resident is never duplicated.
func replicaEligible(inst Instance, req Request) bool {
	if req.Single <= 0 {
		return false
	}
	positive := 0
	for _, bytes := range inst.Vector {
		if bytes > 0 {
			positive++
		}
	}
	return positive == 1
}

// emptyInactiveGPUForReplica returns the lowest-ranked GPU that has no resident
// or reservation, is not active, and directly fits a single-GPU request.
func emptyInactiveGPUForReplica(snapshot Snapshot, avail []int64, req Request) (int, bool) {
	for _, gi := range gpuOrder(snapshot) {
		if gpuActive(snapshot, gi) {
			continue
		}
		if avail[gi] < req.Single {
			continue
		}
		if gpuHasResidentOrReservation(snapshot, gi) {
			continue
		}
		return gi, true
	}
	return 0, false
}

func gpuHasResidentOrReservation(snapshot Snapshot, gpu int) bool {
	for _, inst := range snapshot.Instances {
		if inst.Vector[gpu] > 0 {
			return true
		}
	}
	for _, reservation := range snapshot.Reservations {
		if reservation.Vector[gpu] > 0 {
			return true
		}
	}
	return false
}
