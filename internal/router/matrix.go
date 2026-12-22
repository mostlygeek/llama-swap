package router

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/matrix"
	"github.com/mostlygeek/llama-swap/internal/process"
)

type Matrix struct {
	*baseRouter
}

func NewMatrix(conf config.Config, logs *logmon.Group) (*Matrix, error) {
	mtx := conf.Routing.Router.Settings.Matrix
	if mtx == nil {
		return nil, fmt.Errorf("matrix router requires a matrix configuration")
	}
	if mtx.Program() == nil {
		if err := config.ValidateMatrix(mtx, conf.Models); err != nil {
			return nil, fmt.Errorf("compiling matrix configuration: %w", err)
		}
	}
	models, mode := mtx.Program().SynthesizedOrphans()
	switch mode {
	case "synthesized":
		logs.ProxyLogs.Infof("matrix: synthesized set %q = (%s)", matrix.OrphanSetName, strings.Join(models, " | "))
	case "empty":
		logs.ProxyLogs.Infof("matrix: synthesized set %q is empty; +%s terms dropped", matrix.OrphanSetName, matrix.OrphanSetName)
	case "user-defined":
		logs.ProxyLogs.Infof("matrix: set %q is user-defined; orphan synthesis disabled", matrix.OrphanSetName)
	}

	// Build a process for every model in the config. Any model can run alone
	// even if it is not part of a set; this mirrors proxy.NewMatrix. The map
	// is created before the swapper so the swapper's idle source can close
	// over it; the processes are filled in below and the map identity is
	// stable, so the closure sees every model.
	processes := make(map[string]process.Process, len(conf.Models))

	swapper := &matrixSwapper{
		solver: newMatrixSolver(mtx.Program(), mtx.ResolvedEvictCosts(), mtx.EvictionTieBreaker),
		logger: logs.ProxyLogs,
	}
	if mtx.EvictionTieBreaker == config.EvictionTieBreakerLRU {
		// The lru idle source: a model is idle only while it is ready and
		// has a baseline. A model that is not ready (still loading, or
		// stopping) is mid-transition, and its zero baseline would otherwise
		// read as "idle since before time" and make lru prefer it over every
		// genuinely idle model. Busy models are filtered by idleAges.
		swapper.idleOf = func(id string, now time.Time) time.Duration {
			proc, ok := processes[id]
			if !ok || proc.State() != process.StateReady {
				return 0
			}
			last := proc.LastUse()
			if last.IsZero() {
				return 0
			}
			if d := now.Sub(last); d > 0 {
				return d
			}
			return 0
		}
	}

	base, err := newBaseRouter("matrix", conf, processes, logs.ProxyLogs, swapper)
	if err != nil {
		return nil, fmt.Errorf("creating base router: %w", err)
	}

	for mid, modelCfg := range conf.Models {
		procLog := logmon.NewWriter(logs.UpstreamLogs)
		p, err := process.New(base.procCtx, mid, modelCfg, procLog, logs.ProxyLogs)
		if err != nil {
			base.shutdownFn()
			base.procCancel()
			return nil, fmt.Errorf("creating process for %q: %w", mid, err)
		}
		processes[mid] = p
	}

	r := &Matrix{baseRouter: base}
	go base.run()
	return r, nil
}

// matrixSwapper decides evictions by asking the matrix solver against the
// running set the scheduler hands it.
//
// FIFO plans and commits a swap on the same event-loop goroutine, so
// OnSwapStart can log the decision that was just made.
type matrixSwapper struct {
	solver *matrixSolver
	logger *logmon.Monitor
	// idleOf reports how long a model has gone without finishing a
	// request, measured against now, for the lru tie-breaker; NewMatrix
	// wires it to the process table and tests inject fixed ages. Nil in
	// lexical mode.
	idleOf func(id string, now time.Time) time.Duration

	lastTarget   string
	lastRunning  []string
	lastInFlight map[string]int
	lastResult   solveResult
	lastValid    bool
}

// idleAges builds the solver's idle map for one decision: the idle window
// of every running model that is not already serving a request. One
// timestamp is captured per decision and every age is measured against
// it, so the ages are mutually consistent and the comparison is a pure
// function of the models' baselines. A model with requests in flight is
// serving, not idle, however old its baseline; a model whose idleOf
// reports zero (not ready, or baseline never set) is left out and so
// ranks as freshly idle-zero — never the lru choice.
func (p *matrixSwapper) idleAges(running []string, inFlight map[string]int) map[string]time.Duration {
	if p.idleOf == nil {
		return nil
	}
	now := time.Now()
	idle := make(map[string]time.Duration, len(running))
	for _, model := range running {
		if inFlight[model] > 0 {
			continue
		}
		if d := p.idleOf(model, now); d > 0 {
			idle[model] = d
		}
	}
	return idle
}

func (p *matrixSwapper) EvictionFor(target string, running []string, inFlight map[string]int) []string {
	// An lru decision depends on idle ages, which advance with time and
	// are not part of any cache key, so it is never reused for a later
	// decision. The result is still stored: OnSwapStart logs it, so the
	// log names the victims the scheduler actually committed.
	if p.solver.tieBreaker != config.EvictionTieBreakerLRU && p.storedMatches(target, running, inFlight) {
		return p.lastResult.Evict
	}
	p.commit(target, running, inFlight, p.solver.Solve(target, running, inFlight, p.idleAges(running, inFlight)))
	return p.lastResult.Evict
}

// storedMatches reports whether the stored decision was made against these
// exact inputs.
func (p *matrixSwapper) storedMatches(target string, running []string, inFlight map[string]int) bool {
	return p.lastValid && p.lastTarget == target && slices.Equal(p.lastRunning, running) && maps.Equal(p.lastInFlight, inFlight)
}

// commit stores a decision as the current one. Lexical mode may reuse it
// for a later identical decision (EvictionFor checks storedMatches); lru
// never does. Both policies log it from OnSwapStart.
func (p *matrixSwapper) commit(target string, running []string, inFlight map[string]int, result solveResult) {
	p.lastTarget = target
	p.lastRunning = slices.Clone(running)
	p.lastInFlight = maps.Clone(inFlight)
	p.lastResult = result
	p.lastValid = true
}

func (p *matrixSwapper) OnSwapStart(target string, running []string, inFlight map[string]int) {
	// Log the decision the scheduler committed. When the stored result was
	// made against these same inputs, use it as it stands: re-solving under
	// lru would see idle ages that advanced since the decision and could
	// name victims different from the models really being stopped. The
	// scheduler calls EvictionFor immediately before starting the swap, so
	// the store branch is defensive.
	if !p.storedMatches(target, running, inFlight) {
		p.commit(target, running, inFlight, p.solver.Solve(target, running, inFlight, p.idleAges(running, inFlight)))
	}
	result := p.lastResult
	switch {
	case len(result.Evict) > 0:
		p.logger.Infof("matrix: model=%s set=%s dsl=%q evict=%v target=%v cost=%d",
			target, result.SetName, result.DSL, result.Evict, result.TargetSet, result.TotalCost)
	case len(running) == 0:
		p.logger.Infof("matrix: model=%s starting (no models running)", target)
	default:
		p.logger.Debugf("matrix: model=%s already running in set=%s dsl=%q", target, result.SetName, result.DSL)
	}
}
