package router

import (
	"fmt"
	"maps"
	"slices"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
)

// Capacity shares process and scheduling machinery with Group and Matrix.
type Capacity struct {
	*baseRouter
	driverSource *placementDriverSource
}

func (c *Capacity) StartGPUInventoryMonitor() {
	c.baseRouter.startGPUInventoryMonitor()
	if c.driverSource != nil {
		c.driverSource.Start(c.shutdownCtx, func() { c.handleGPUInventoryChange() })
	}
}

// NewCapacity validates resource limits and starts a router using the shared
// process lifecycle and scheduler with capacity-based eviction planning. When
// capacity.placement is configured it opts FIFO into placement mode before the
// run loop starts; otherwise the legacy pools lifecycle is unchanged.
func NewCapacity(conf config.Config, logs *logmon.Group) (*Capacity, error) {
	return NewCapacityWithMetrics(conf, logs, nil)
}

// NewCapacityWithMetrics is NewCapacity with a source of GPU utilization
// metrics. In placement mode each GPU snapshot merges the latest sample by GPU
// UUID; a nil metrics source keeps the legacy behavior.
func NewCapacityWithMetrics(conf config.Config, logs *logmon.Group, metrics MetricSnapshot) (*Capacity, error) {
	capacity := conf.Routing.Router.Settings.Capacity
	if capacity != nil && capacity.Placement != nil {
		if err := config.ResolveAutomaticPlacementGPUs(capacity.Placement); err != nil {
			return nil, fmt.Errorf("resolving placement GPUs: %w", err)
		}
	}
	if err := config.ValidateCapacity(capacity, conf.Models); err != nil {
		return nil, err
	}

	placementEnabled := capacity.Placement != nil
	var placementGPUs []scheduler.GPU
	var placementConfig scheduler.PlacementConfig
	var driverSource *placementDriverSource
	var replicaIDs []string
	var replicaModels map[string]config.ModelConfig
	if placementEnabled {
		for _, id := range slices.Sorted(maps.Keys(conf.Models)) {
			model := conf.Models[id]
			if err := process.ValidateGPUCommandForGPUs(model, len(capacity.Placement.GPUs)); err != nil {
				return nil, fmt.Errorf("model %q: %w", id, err)
			}
			args, _ := model.SanitizedCommand()
			if len(args) > 0 && !process.IsLlamaServerCommand(args) {
				if model.Placement != nil && (len(model.Placement.SplitMiB) > 0 || model.Placement.MaxReplicas > 1 || model.Placement.MaxContextTokens > 0) {
					return nil, fmt.Errorf("model %q: non-llama placement supports one GPU only; splitMiB, replicas, and context overrides are unsupported", id)
				}
			}
			if model.Placement == nil {
				return nil, fmt.Errorf("model %q: placement is required when capacity placement is active", id)
			}
			if model.Placement.SingleMiB <= 0 && len(model.Placement.SplitMiB) == 0 {
				return nil, fmt.Errorf("model %q: placement.singleMiB must be positive unless splitMiB is configured", id)
			}
		}
		placementGPUs = placementGPUList(capacity.Placement)
		var err error
		placementConfig, err = newPlacementConfig(conf, placementGPUs)
		if err != nil {
			return nil, err
		}
		replicaModels, err = config.PlacementReplicaCommands(conf.Models, conf.StartPort)
		if err != nil {
			return nil, err
		}
		replicaIDs = placementReplicaIDs(conf.Models)
	}

	planner := &capacitySwapper{capacity: capacity, models: conf.Models, logger: logs.ProxyLogs}
	processes := make(map[string]process.Process, len(conf.Models))
	base, err := newBaseRouter("capacity", conf, processes, logs.ProxyLogs, planner)
	if err != nil {
		return nil, fmt.Errorf("creating base router: %w", err)
	}
	cleanup := func() {
		base.shutdownFn()
		base.procCancel()
	}
	for id, model := range conf.Models {
		p, err := process.New(base.procCtx, id, model, logmon.NewWriter(logs.UpstreamLogs), logs.ProxyLogs)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("creating process for %q: %w", id, err)
		}
		processes[id] = p
	}
	if len(replicaIDs) > 0 {
		base.logicalByProcess = make(map[string]string, len(replicaIDs))
	}
	for _, id := range replicaIDs {
		physical := scheduler.ReplicaKey(id)
		p, err := process.New(base.procCtx, physical, replicaModels[id], logmon.NewWriter(logs.UpstreamLogs), logs.ProxyLogs)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("creating replica process for %q: %w", id, err)
		}
		processes[physical] = p
		base.logicalByProcess[physical] = id
	}
	if placementEnabled {
		fifo, ok := base.schedule.(*scheduler.FIFO)
		if !ok {
			cleanup()
			return nil, fmt.Errorf("capacity placement requires the fifo scheduler")
		}
		if metrics != nil {
			placementConfig.GPUs = placementGPUsWithMetrics(placementConfig.GPUs, metrics)
		}
		baseGPUs := placementConfig.GPUs
		driverSource = &placementDriverSource{base: baseGPUs, query: hw.QueryNvidiaPlacementFor, warnf: logs.ProxyLogs.Warnf}
		driverSource.instanceIDs = func() map[int]string {
			owned := make(map[int]string, len(processes))
			for id, proc := range processes {
				if provider, ok := proc.(interface{ CurrentPID() int }); ok {
					if pid := provider.CurrentPID(); pid > 0 {
						owned[pid] = id
					}
				}
			}
			return owned
		}
		driverSource.expectedMemory = base.expectedPlacementMemory
		placementConfig.InstanceMemory = driverSource.InstanceMemory
		base.placementGPUs = placementGPUs
		staticGPUs := placementConfig.GPUs
		placementConfig.GPUStartBlocked = base.gpuStartBlocked
		placementConfig.GPUs = func() []scheduler.GPU {
			gpus := staticGPUs()
			if driverSource.started.Load() {
				gpus = driverSource.GPUs()
			}
			if inventory := base.gpuMonitor.Load(); inventory != nil {
				offline := inventory.Snapshot()
				for i := range gpus {
					gpus[i].Offline = gpus[i].Offline || offline[gpus[i].UUID]
					gpus[i].Suspect = gpus[i].Suspect || inventory.Suspect(gpus[i].UUID)
					if gpus[i].UnavailableReason == "" && gpus[i].Offline {
						gpus[i].UnavailableReason = "GPU inventory probe reports the device offline"
					} else if gpus[i].UnavailableReason == "" && gpus[i].Suspect {
						gpus[i].UnavailableReason = "GPU inventory probe is uncertain"
					}
				}
			}
			return gpus
		}
		if err := fifo.EnablePlacement(placementConfig); err != nil {
			cleanup()
			return nil, fmt.Errorf("enabling capacity placement: %w", err)
		}
	}
	go base.run()
	return &Capacity{baseRouter: base, driverSource: driverSource}, nil
}

type capacitySwapper struct {
	capacity      *config.CapacityConfig
	searchLimit   int // zero uses the production node budget; tests may lower it
	searchNodes   int
	searchLimited bool
	models        map[string]config.ModelConfig
	logger        *logmon.Monitor

	// The scheduler plans and commits on a single event-loop goroutine.
	lastTarget   string
	lastRunning  []string
	lastInFlight map[string]int
	lastEvict    []string
	lastValid    bool
}

// EvictionFor plans evictions for a resident snapshot, caching the decision for
// the scheduler's subsequent OnSwapStart call on the same event-loop goroutine.
func (s *capacitySwapper) EvictionFor(target string, running []string, inFlight map[string]int) []string {
	if s.lastValid && s.lastTarget == target && slices.Equal(s.lastRunning, running) && maps.Equal(s.lastInFlight, inFlight) {
		return s.lastEvict
	}
	evict := s.evictionFor(target, running, inFlight)
	s.lastTarget = target
	s.lastRunning = slices.Clone(running)
	s.lastInFlight = maps.Clone(inFlight)
	s.lastEvict = evict
	s.lastValid = true
	return evict
}

// evictionFor minimizes total cost, eviction count, then sorted IDs among idle
// models if they can free enough capacity, or all resident models otherwise.
// A feasible greedy seed keeps the decision safe if the search budget runs out.
func (s *capacitySwapper) evictionFor(target string, running []string, inFlight map[string]int) []string {
	s.searchNodes, s.searchLimited = 0, false
	pools := slices.Sorted(maps.Keys(s.capacity.Pools))
	totals := make([]int64, len(pools))
	need := make([]int64, len(pools))
	for p, pool := range pools {
		totals[p] = s.capacity.Pools[pool]
		need[p] = s.models[target].Capacities[pool]
	}
	ids := slices.Clone(running)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var candidates []string
	var usage [][]int64
	var idleCapacity []int64
	if len(inFlight) > 0 {
		idleCapacity = make([]int64, len(pools))
	}
	for _, id := range ids {
		if id == target {
			continue
		}
		candidates = append(candidates, id)
		vector := make([]int64, len(pools))
		for p, pool := range pools {
			vector[p] = s.models[id].Capacities[pool]
		}
		usage = append(usage, vector)
		for p, amount := range vector {
			need[p] += amount
		}
		if idleCapacity != nil && inFlight[id] <= 0 {
			for p, amount := range vector {
				idleCapacity[p] += amount
			}
		}
	}
	fits := func(freed []int64) bool {
		for p := range need {
			if freed[p] < need[p] {
				return false
			}
		}
		return true
	}
	for p := range need {
		need[p] -= totals[p]
	}
	if fits(make([]int64, len(totals))) {
		return nil
	}
	if idleCapacity != nil && fits(idleCapacity) {
		idleCandidates, idleUsage := candidates[:0], usage[:0]
		for i, id := range candidates {
			if inFlight[id] <= 0 {
				idleCandidates = append(idleCandidates, id)
				idleUsage = append(idleUsage, usage[i])
			}
		}
		candidates, usage = idleCandidates, idleUsage
	}
	// Suffix sums also bound feasibility without overflowing validated totals.
	suffix := make([][]int64, len(candidates)+1)
	suffix[len(candidates)] = make([]int64, len(totals))
	for i := len(candidates) - 1; i >= 0; i-- {
		suffix[i] = slices.Clone(suffix[i+1])
		for p, amount := range usage[i] {
			suffix[i][p] += amount
		}
	}
	// Start by evicting all candidates, then retain expensive models whenever
	// possible. Deterministic ordering makes budget-limited results repeatable.
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		ca, cb := s.models[candidates[a]].EvictCost, s.models[candidates[b]].EvictCost
		if ca > cb {
			return -1
		}
		if ca < cb {
			return 1
		}
		return a - b
	})
	freed := slices.Clone(suffix[0])
	selected := make([]bool, len(candidates))
	for i := range selected {
		selected[i] = true
	}
	for _, i := range order {
		for p, amount := range usage[i] {
			freed[p] -= amount
		}
		if fits(freed) {
			selected[i] = false
		} else {
			for p, amount := range usage[i] {
				freed[p] += amount
			}
		}
	}
	var best []string
	var bestCost int64
	for i, id := range candidates {
		if selected[i] {
			best = append(best, id)
			bestCost += s.models[id].EvictCost
		}
	}
	limit := s.searchLimit
	if limit <= 0 {
		limit = 100000
	}
	clear(freed)
	chosen := make([]string, 0, len(candidates))
	var search func(int, int64)
	search = func(i int, cost int64) {
		if s.searchNodes >= limit {
			s.searchLimited = true
			return
		}
		s.searchNodes++
		if fits(freed) {
			if cost < bestCost || cost == bestCost && (len(chosen) < len(best) || len(chosen) == len(best) && slices.Compare(chosen, best) < 0) {
				best = slices.Clone(chosen)
				bestCost = cost
			}
			return
		}
		// Equal costs can still improve count or IDs, especially when costs
		// default to zero. An infeasible partial set needs at least one more
		// victim, so it cannot improve a same-cost set of this size or smaller.
		if i == len(candidates) || cost > bestCost || cost == bestCost && len(chosen) >= len(best) {
			return
		}
		for p := range need {
			if freed[p]+suffix[i][p] < need[p] {
				return
			}
		}
		chosen = append(chosen, candidates[i])
		for p, amount := range usage[i] {
			freed[p] += amount
		}
		search(i+1, cost+s.models[candidates[i]].EvictCost)
		for p, amount := range usage[i] {
			freed[p] -= amount
		}
		chosen = chosen[:len(chosen)-1]
		search(i+1, cost)
	}
	search(0, 0)
	if s.searchLimited {
		// A cheaper result found before the cutoff can still contain redundant
		// zero-cost victims. Retain each removable model even if the search
		// did not have time to improve the eviction-count tie breaker.
		clear(freed)
		for _, id := range best {
			for p, pool := range pools {
				freed[p] += s.models[id].Capacities[pool]
			}
		}
		for i := len(best) - 1; i >= 0; i-- {
			model := s.models[best[i]]
			for p, pool := range pools {
				freed[p] -= model.Capacities[pool]
			}
			if fits(freed) {
				best = slices.Delete(best, i, i+1)
			} else {
				for p, pool := range pools {
					freed[p] += model.Capacities[pool]
				}
			}
		}
	}
	return best
}

// OnSwapStart logs the cached eviction plan when the scheduler begins a swap.
func (s *capacitySwapper) OnSwapStart(target string, running []string, inFlight map[string]int) {
	evict := s.EvictionFor(target, running, inFlight)
	if len(evict) > 0 {
		s.logger.Infof("capacity: model=%s evict=%v pools=%v search_nodes=%d search_limited=%t", target, evict, s.capacity.Pools, s.searchNodes, s.searchLimited)
	}
}
