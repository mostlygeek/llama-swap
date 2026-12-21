package scheduler

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// PlacementTimer is the optional event-loop extension implemented by FIFO.
// The router owns one stoppable timer for placement mode: after every event it
// asks NextPlacementDelay and, when ok, arms the timer; when the timer fires it
// calls OnPlacementTimer. ok=false means nothing is scheduled, so the timer
// stays stopped and legacy mode never allocates one.
type PlacementTimer interface {
	NextPlacementDelay() (time.Duration, bool)
	OnPlacementTimer()
}

// PlacementTimeoutError is granted to a request whose queue deadline expired
// before placement could serve it. It is an HTTPError so the client gets a
// retryable 503 instead of a generic 500.
type PlacementTimeoutError struct {
	Model     string
	Timeout   time.Duration
	Occupying []string
}

func (e PlacementTimeoutError) Error() string {
	message := "placement queue timeout for " + e.Model + " after " + e.Timeout.String()
	if len(e.Occupying) > 0 {
		message += "; GPU capacity was occupied by " + strings.Join(e.Occupying, ", ")
	}
	return message
}

func (e PlacementTimeoutError) StatusCode() int { return http.StatusServiceUnavailable }

func (e PlacementTimeoutError) Header() http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("Retry-After", "1")
	return header
}

func (e PlacementTimeoutError) Body() []byte {
	return swaputil.NewErrorEnvelope(e.StatusCode(), e.Error(), "queue_timeout").JSON()
}

// placementDeadline is one admitted request's absolute deadline. It is set
// once at admission and never moved: a replan cannot extend it.
type placementDeadline struct {
	at      time.Time
	timeout time.Duration
}

const placementRetryPeriod = time.Second

func (s *FIFO) armPlacementRetry(now time.Time) {
	if s.placement.placementRetryAt.IsZero() || !now.Before(s.placement.placementRetryAt) {
		s.placement.placementRetryAt = now.Add(placementRetryPeriod)
	}
}

// NextPlacementDelay reports how long the router may wait before the next
// placement lifecycle event. ok is false in legacy mode and whenever no queue
// deadline or model TTL is pending.
func (s *FIFO) NextPlacementDelay() (time.Duration, bool) {
	if s.placement == nil {
		return 0, false
	}
	return s.nextPlacementDelay(s.placement.cfg.Clock())
}

func (s *FIFO) nextPlacementDelay(now time.Time) (time.Duration, bool) {
	var next time.Time
	found := false
	consider := func(deadline time.Time) {
		if !found || deadline.Before(next) {
			next = deadline
			found = true
		}
	}
	for _, deadline := range s.placement.deadlines {
		consider(deadline.at)
	}
	if !s.placement.placementRetryAt.IsZero() {
		consider(s.placement.placementRetryAt)
	}
	if s.placement.cfg.EvictionPolicy == "demand" {
		for _, req := range s.queued {
			if req.Respond == nil {
				continue
			}
			arrival, ok := s.placement.arrivals[req.Respond]
			if !ok {
				continue
			}
			release := arrival.Add(placementDemandRetentionWindow)
			if now.Before(release) {
				consider(release)
			}
		}
	}
	if len(s.placement.moves) > 0 {
		consider(now.Add(time.Second))
	}
	for _, resident := range s.placement.residents {
		if resident.draining && !resident.drainRetry.IsZero() {
			consider(resident.drainRetry)
		}
		if deadline, ok := s.ttlDeadline(resident); ok {
			consider(deadline)
		}
	}
	if !found {
		return 0, false
	}
	delay := next.Sub(now)
	if delay < 0 {
		delay = 0
	}
	return delay, true
}

// OnPlacementTimer resolves every due queue deadline and TTL, then reconciles
// and drains against a fresh snapshot. It is a no-op in legacy mode.
func (s *FIFO) OnPlacementTimer() {
	if s.placement == nil {
		return
	}
	now := s.placement.cfg.Clock()
	if !s.placement.placementRetryAt.IsZero() && !now.Before(s.placement.placementRetryAt) {
		s.placement.placementRetryAt = time.Time{}
	}
	s.expirePlacementWaiters(now)
	s.expirePlacementTTL(now)
	s.reconcileResidents(now)
	s.drainQueuePlacement()
}

// recordPlacementDeadline starts the one deadline an admitted request ever
// gets. It is a no-op when deadlines are disabled or the request has no reply
// channel to identify it by.
func (s *FIFO) recordPlacementDeadline(req HandlerReq, now time.Time) {
	if req.Respond != nil {
		s.placement.arrivals[req.Respond] = now
	}
	timeout := s.placement.cfg.QueueTimeout
	if timeout <= 0 || req.Respond == nil {
		return
	}
	s.placement.deadlines[req.Respond] = placementDeadline{at: now.Add(timeout), timeout: timeout}
}

func (s *FIFO) placementDeadlineFor(req HandlerReq) (placementDeadline, bool) {
	if s.placement == nil || req.Respond == nil {
		return placementDeadline{}, false
	}
	deadline, ok := s.placement.deadlines[req.Respond]
	return deadline, ok
}

// forgetPlacementDeadline drops the request's deadline entry. Every path that
// resolves a waiter calls it exactly once so no waiter reference is retained.
func (s *FIFO) forgetPlacementDeadline(req HandlerReq) {
	if s.placement == nil || req.Respond == nil {
		return
	}
	delete(s.placement.deadlines, req.Respond)
	delete(s.placement.arrivals, req.Respond)
}

// expiredPlacementWaiter resolves req with PlacementTimeoutError when its
// deadline has passed and reports whether it did. It releases the request's
// logical slot exactly once and never grants service. A caller that already
// went away is released without a grant. The active load, if any, keeps its
// committed reservation: only this waiter's slot is freed.
func (s *FIFO) expiredPlacementWaiter(req HandlerReq, now time.Time) bool {
	deadline, ok := s.placementDeadlineFor(req)
	if !ok || now.Before(deadline.at) {
		return false
	}
	s.forgetPlacementDeadline(req)
	s.releaseContextTransition(req)
	canonical := s.placement.canonical(req.Model)
	if reqCancelled(req) {
		s.logger.Debugf("%s: dropping cancelled request for %s at placement deadline", s.name, req.Model)
		if canonical != "" {
			s.release(canonical)
		}
		s.updateManualRequest(req, "cancelled", "", "client cancelled before placement timeout")
		return true
	}
	s.logger.Debugf("%s: request for %s timed out after %s waiting for placement", s.name, req.Model, deadline.timeout)
	if canonical != "" {
		s.release(canonical)
	}
	s.updateManualRequest(req, "error", "", "placement queue timeout")
	occupying := make([]string, 0, len(s.placement.residents))
	for _, resident := range s.placement.residents {
		if resident != nil && resident.committed && resident.logicalID != "" {
			occupying = append(occupying, resident.logicalID)
		}
	}
	sort.Strings(occupying)
	s.effects.GrantError(req, PlacementTimeoutError{Model: canonical, Timeout: deadline.timeout, Occupying: occupying})
	return true
}

// expirePlacementWaiters walks the queue and every load's waiters, resolving
// due deadlines. Requests that are not due stay where they were.
func (s *FIFO) expirePlacementWaiters(now time.Time) {
	if len(s.placement.deadlines) == 0 {
		return
	}
	if len(s.queued) > 0 {
		pending := s.queued
		kept := pending[:0]
		for _, req := range pending {
			if !s.expiredPlacementWaiter(req, now) {
				kept = append(kept, req)
			}
		}
		s.queued = kept
	}
	for _, sw := range s.active {
		if len(sw.waiters) == 0 {
			continue
		}
		kept := sw.waiters[:0]
		for _, waiter := range sw.waiters {
			if !s.expiredPlacementWaiter(waiter, now) {
				kept = append(kept, waiter)
			}
		}
		sw.waiters = kept
	}
	broadcastQueuePositions(s.queued)
}

// ttlDeadline returns when an idle resident may be unloaded automatically. It
// refuses protected, loading/committed, active, victimized and soon-to-be-
// reused instances, so TTL can never terminate work the scheduler still owns.
func (s *FIFO) ttlDeadline(resident *placementResident) (time.Time, bool) {
	if resident == nil || resident.protected || resident.committed || resident.state != InstanceReady {
		return time.Time{}, false
	}
	model, ok := s.placement.cfg.Models[resident.logicalID]
	if !ok {
		return time.Time{}, false
	}
	ttl := s.residentTTL(model, resident)
	if ttl <= 0 {
		return time.Time{}, false
	}
	if s.inFlight[resident.key] > 0 {
		return time.Time{}, false
	}
	if s.placementVictimizes(resident.key) {
		return time.Time{}, false
	}
	if s.placementReusePending(resident.logicalID) {
		return time.Time{}, false
	}
	deadline := resident.lastActive.Add(ttl)
	if resident.ttlRetry.After(deadline) {
		deadline = resident.ttlRetry
	}
	return deadline, true
}

// residentTTL lets an explicitly configured replica timeout override the
// model timeout. A zero replica timeout inherits the model's normal TTL.
func (s *FIFO) residentTTL(model PlacementModel, resident *placementResident) time.Duration {
	if resident != nil && resident.key == ReplicaKey(resident.logicalID) && model.ReplicaTTL > 0 {
		return model.ReplicaTTL
	}
	return model.TTL
}

// placementReusePending reports whether a queued or loading request would be
// served by this logical model, in which case its resident must stay.
func (s *FIFO) placementReusePending(logicalID string) bool {
	for _, queued := range s.queued {
		if s.placement.canonical(queued.Model) == logicalID {
			return true
		}
	}
	for _, sw := range s.active {
		if sw.placement == nil {
			continue
		}
		for _, waiter := range sw.waiters {
			if s.placement.canonical(waiter.Model) == logicalID {
				return true
			}
		}
	}
	return false
}

// expirePlacementTTL stops due idle instances and forgets their VRAM only
// after the process is confirmed stopped or shut down. A stop that does not
// settle keeps the resident accounted and backs off by one more TTL.
func (s *FIFO) expirePlacementTTL(now time.Time) {
	p := s.placement
	due := make([]string, 0, len(p.residents))
	for key, resident := range p.residents {
		deadline, ok := s.ttlDeadline(resident)
		if !ok || now.Before(deadline) {
			continue
		}
		due = append(due, key)
	}
	sort.Strings(due)

	for _, key := range due {
		resident := p.residents[key]
		deadline, ok := s.ttlDeadline(resident)
		if !ok || now.Before(deadline) {
			continue
		}
		model := p.cfg.Models[resident.logicalID]
		s.logger.Debugf("%s: unloading idle %s after TTL", s.name, key)
		s.effects.StopProcesses(model.UnloadTimeout, []string{key})
		state, known := s.effects.ModelState(key)
		if !known || (state != process.StateStopped && state != process.StateShutdown) {
			s.logger.Warnf("%s: TTL unload of %s did not settle (state %v), keeping its memory accounted", s.name, key, state)
			ttl := s.residentTTL(model, resident)
			resident.ttlRetry = now.Add(ttl)
			continue
		}
		delete(p.residents, key)
		if s.inFlight[key] == 0 {
			delete(p.logicalByPhysical, key)
		}
	}
}
