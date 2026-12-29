package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

type selectorContextKey struct{}

func withSelectorContext(r *http.Request, selectorID string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), selectorContextKey{}, selectorID))
}

func selectorFromContext(ctx context.Context) string {
	selectorID, _ := ctx.Value(selectorContextKey{}).(string)
	return selectorID
}

type spilloverTarget struct {
	target  string
	modelID string
	local   bool
}

type selectorSpilloverState struct {
	mu        sync.Mutex
	spillover int
	targets   []spilloverTarget
	inflight  map[string]int
	rr        uint64
}

type selectorSpilloverTracker struct {
	states map[string]*selectorSpilloverState
}

func newSelectorSpilloverTracker(cfg config.Config) *selectorSpilloverTracker {
	tracker := &selectorSpilloverTracker{states: make(map[string]*selectorSpilloverState)}
	for selectorID, selector := range cfg.Selectors {
		if selector.Strategy != config.SelectorStrategySpillover {
			continue
		}
		state := &selectorSpilloverState{
			spillover: selector.Settings.Spillover,
			targets:   make([]spilloverTarget, 0, len(selector.Targets)),
			inflight:  make(map[string]int, len(selector.Targets)),
		}
		for _, target := range selector.Targets {
			modelID, local := cfg.RealModelName(target)
			if !local {
				if peerID, peerModelID, found := cfg.ResolvePeerModel(target); found {
					modelID = config.PeerModelFQN(peerID, peerModelID)
				} else {
					// A model expected from a peer's catalog.
					modelID = target
				}
			}
			state.targets = append(state.targets, spilloverTarget{
				target:  target,
				modelID: modelID,
				local:   local,
			})
		}
		tracker.states[selectorID] = state
	}
	return tracker
}

func (t *selectorSpilloverTracker) release(selectorID, target string) {
	if t == nil {
		return
	}
	state := t.states[selectorID]
	if state == nil {
		return
	}
	state.mu.Lock()
	for _, candidate := range state.targets {
		if candidate.target == target && state.inflight[candidate.modelID] > 0 {
			state.inflight[candidate.modelID]--
			break
		}
	}
	state.mu.Unlock()
}

// CreateSelectorMiddleware resolves selector model IDs after profile rewrites
// and before the normal request context, filters, routing, and metrics pipeline.
func CreateSelectorMiddleware(s *Server) chain.Middleware {
	spillovers := newSelectorSpilloverTracker(s.cfg)
	var ignored []string
	for selectorID, selector := range s.cfg.Selectors {
		if !s.cfg.SelectorEnabled(selector) {
			ignored = append(ignored, selectorID)
		}
	}
	if len(ignored) > 0 {
		slices.Sort(ignored)
		s.logs.ProxyLogs.Warnf("selector: ignoring fit selectors %v: strategy fit requires routing.router.use: capacity", ignored)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(s.cfg.Selectors) == 0 {
				next.ServeHTTP(w, r)
				return
			}

			model, err := swaputil.ExtractModel(r)
			if err != nil || model == "" {
				next.ServeHTTP(w, r)
				return
			}
			selector, found := s.cfg.Selectors[model]
			if !found {
				next.ServeHTTP(w, r)
				return
			}
			if !s.cfg.SelectorEnabled(selector) {
				// Answer here: passing it on could reach a peer model that
				// shares the selector's bare name.
				swaputil.SendResponse(w, r, http.StatusNotFound,
					fmt.Sprintf("selector %q is disabled: strategy %q requires routing.router.use: capacity", model, selector.Strategy))
				return
			}

			var target string
			switch selector.Strategy {
			case config.SelectorStrategyPin:
				target, err = strategyPin(selector)
			case config.SelectorStrategyWarm:
				target, err = strategyWarm(s.cfg, selector, s.local.RunningModels())
			case config.SelectorStrategyWarmCluster:
				target, err = s.strategyWarmCluster(r, selector)
				if errors.Is(err, errNoGrantedTarget) {
					swaputil.SendResponse(w, r, http.StatusForbidden, err.Error())
					return
				}
			case config.SelectorStrategySpillover:
				target, err = strategySpillover(model, spillovers, s.local.RunningModels())
			case config.SelectorStrategyFit:
				target, err = strategyFit(r.Context(), s.cfg, selector, s.local)
				if errors.Is(err, errNoFit) {
					swaputil.SendResponse(w, r, http.StatusTooManyRequests, err.Error())
					return
				}
			default:
				err = fmt.Errorf("unknown selector strategy %q", selector.Strategy)
			}
			if err != nil {
				swaputil.SendResponse(w, r, http.StatusServiceUnavailable, err.Error())
				return
			}

			updated, err := swaputil.ReplaceRequestModel(r, model, target)
			if err != nil {
				if selector.Strategy == config.SelectorStrategySpillover {
					spillovers.release(model, target)
				}
				swaputil.SendResponse(w, r, http.StatusBadRequest, err.Error())
				return
			}

			s.logs.ProxyLogs.Debugf("selector: id=%s target=%s", model, target)

			if selector.Strategy == config.SelectorStrategySpillover {
				modelConfig, _, local := s.cfg.FindConfig(target)
				if local && modelConfig.Compat.IgnoreWebsockets && swaputil.IsWebSocketUpgrade(updated) {
					// strategySpillover reserves while choosing. Release immediately
					// so a long-lived ignored websocket does not affect later choices.
					spillovers.release(model, target)
				} else {
					defer spillovers.release(model, target)
				}
			}
			next.ServeHTTP(w, withSelectorContext(updated, model))
		})
	}
}

func strategyPin(selector config.SelectorConfig) (string, error) {
	if len(selector.Targets) == 0 {
		return "", fmt.Errorf("selector has no targets")
	}
	return selector.Targets[0], nil
}

func strategyWarm(cfg config.Config, selector config.SelectorConfig, running map[string]process.ProcessState) (string, error) {
	if len(selector.Targets) == 0 {
		return "", fmt.Errorf("selector has no targets")
	}

	for _, target := range selector.Targets {
		modelID, _ := cfg.RealModelName(target)
		if running[modelID] == process.StateReady {
			return target, nil
		}
	}
	for _, target := range selector.Targets {
		modelID, _ := cfg.RealModelName(target)
		if running[modelID] == process.StateStarting {
			return target, nil
		}
	}
	return selector.Targets[0], nil
}

// Give all probes a single budget so adding a slow peer cannot multiply
// the delay before an inference request.
const warmClusterTimeout = 250 * time.Millisecond

var errNoGrantedTarget = errors.New("forbidden: model not allowed")

func (s *Server) strategyWarmCluster(r *http.Request, selector config.SelectorConfig) (string, error) {
	type host struct {
		running map[string]process.ProcessState
		known   bool
	}
	type candidate struct {
		target, modelID string
		host            *host
	}
	local := &host{running: s.local.RunningModels(), known: true}
	peers := make(map[string]*host)
	var targets []candidate
	denied := false
	for _, target := range selector.Targets {
		if id, ok := s.cfg.RealModelName(target); ok {
			if !canUseModel(r, id) {
				denied = true
				continue
			}
			targets = append(targets, candidate{target, id, local})
			if local.running[id] == process.StateReady {
				// Only an earlier peer can beat a ready local target.
				if len(peers) == 0 {
					return target, nil
				}
				break
			}
			continue
		}
		peerID, id, ok := s.cfg.ResolvePeerModel(target)
		if !ok {
			continue // not in the peer's current catalog
		}
		if !canUseModel(r, config.PeerModelFQN(peerID, id)) {
			denied = true
			continue
		}
		if peers[peerID] == nil {
			peers[peerID] = &host{}
		}
		targets = append(targets, candidate{target, id, peers[peerID]})
	}
	if len(targets) == 0 {
		if denied {
			return "", errNoGrantedTarget
		}
		return "", fmt.Errorf("selector has no routable targets")
	}

	ctx := r.Context()
	probeCtx, cancel := context.WithTimeout(ctx, warmClusterTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for id, peer := range peers {
		wg.Go(func() {
			states, err := s.peer.RunningOnPeer(probeCtx, id)
			if err == nil {
				peer.running, peer.known = states, true
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var starting, empty string
	for _, c := range targets {
		if !c.host.known {
			continue
		}
		switch c.host.running[c.modelID] {
		case process.StateReady:
			return c.target, nil
		case process.StateStarting:
			starting = cmp.Or(starting, c.target)
		default:
			if len(c.host.running) == 0 {
				empty = cmp.Or(empty, c.target)
			}
		}
	}
	return cmp.Or(starting, empty, targets[0].target), nil
}

func strategySpillover(selectorID string, tracker *selectorSpilloverTracker, running map[string]process.ProcessState) (string, error) {
	if tracker == nil || tracker.states[selectorID] == nil {
		return "", fmt.Errorf("spillover selector %q is not configured", selectorID)
	}
	state := tracker.states[selectorID]
	state.mu.Lock()
	defer state.mu.Unlock()

	active := make([]spilloverTarget, 0, len(state.targets))
	cold := make([]spilloverTarget, 0, len(state.targets))
	for _, target := range state.targets {
		if !target.local {
			if state.inflight[target.modelID] > 0 {
				active = append(active, target)
			} else {
				cold = append(cold, target)
			}
			continue
		}

		processState, runningNow := running[target.modelID]
		switch {
		case processState == process.StateStopping || processState == process.StateShutdown:
			continue
		case processState == process.StateReady || processState == process.StateStarting:
			active = append(active, target)
		case state.inflight[target.modelID] > 0:
			active = append(active, target)
		case !runningNow || processState == process.StateStopped:
			cold = append(cold, target)
		}
	}

	if len(active) == 0 {
		if len(cold) == 0 {
			return "", fmt.Errorf("selector %q has no available spillover targets", selectorID)
		}
		return state.reserve(cold[0]), nil
	}

	minimum := state.minimum(active)
	if minimum < state.spillover {
		return state.reserveLeastBusy(active), nil
	}
	if len(cold) > 0 {
		return state.reserve(cold[0]), nil
	}
	return state.reserveLeastBusy(active), nil
}

func (s *selectorSpilloverState) reserve(target spilloverTarget) string {
	s.inflight[target.modelID]++
	return target.target
}

func (s *selectorSpilloverState) reserveLeastBusy(targets []spilloverTarget) string {
	minimum := s.minimum(targets)
	tied := make([]spilloverTarget, 0, len(targets))
	for _, target := range targets {
		if s.inflight[target.modelID] == minimum {
			tied = append(tied, target)
		}
	}
	target := tied[s.rr%uint64(len(tied))]
	s.rr++
	return s.reserve(target)
}

func (s *selectorSpilloverState) minimum(targets []spilloverTarget) int {
	minimum := -1
	for _, target := range targets {
		if count := s.inflight[target.modelID]; minimum < 0 || count < minimum {
			minimum = count
		}
	}
	return minimum
}

// errNoFit is returned by strategyFit when no_evict leaves no target. The
// selector answers 429 so the client can retry once capacity frees up.
var errNoFit = errors.New("no selector target fits without evicting a running model")

// fitWarmth ranks process states for strategyFit: ready, then starting, then
// everything else (cold).
func fitWarmth(state process.ProcessState) int {
	switch state {
	case process.StateReady:
		return 0
	case process.StateStarting:
		return 1
	default:
		return 2
	}
}

// strategyFit asks the router what each target would evict right now and picks
// the cheapest: lowest total evict_cost, then fewest models stopped, then
// ready over starting over cold, then earliest in targets. With no_evict, any
// target that would stop a model is skipped.
func strategyFit(ctx context.Context, cfg config.Config, selector config.SelectorConfig, local router.LocalRouter) (string, error) {
	if len(selector.Targets) == 0 {
		return "", fmt.Errorf("selector has no targets")
	}
	modelIDs := make([]string, len(selector.Targets))
	for i, target := range selector.Targets {
		modelIDs[i], _ = cfg.RealModelName(target)
	}
	evictions, err := local.Evictions(ctx, modelIDs...)
	if err != nil {
		return "", err
	}

	best := -1
	var bestEviction router.Eviction
	for i, modelID := range modelIDs {
		eviction, ok := evictions[modelID]
		if !ok {
			continue
		}
		if selector.Settings.NoEvict && len(eviction.Models) > 0 {
			continue
		}
		if best >= 0 && cmp.Or(
			cmp.Compare(eviction.Cost, bestEviction.Cost),
			cmp.Compare(len(eviction.Models), len(bestEviction.Models)),
			cmp.Compare(fitWarmth(eviction.State), fitWarmth(bestEviction.State)),
		) >= 0 {
			continue
		}
		best, bestEviction = i, eviction
	}
	if best < 0 {
		if selector.Settings.NoEvict {
			return "", errNoFit
		}
		return "", fmt.Errorf("no selector target is available")
	}
	return selector.Targets[best], nil
}
