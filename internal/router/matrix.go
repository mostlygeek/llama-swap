package router

import (
	"fmt"
	"maps"
	"slices"
	"strings"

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

	swapper := &matrixSwapper{
		solver: newMatrixSolver(mtx.Program(), mtx.ResolvedEvictCosts()),
		logger: logs.ProxyLogs,
	}

	// Build a process for every model in the config. Any model can run alone
	// even if it is not part of a set; this mirrors proxy.NewMatrix.
	processes := make(map[string]process.Process, len(conf.Models))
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

	lastTarget   string
	lastRunning  []string
	lastInFlight map[string]int
	lastResult   solveResult
	lastValid    bool
}

func (p *matrixSwapper) EvictionFor(target string, running []string, inFlight map[string]int) []string {
	// The solver never evicts for a resident target. Finding its set is
	// only needed for logging, not for each request on the ready path.
	if len(running) == 0 || slices.Contains(running, target) {
		return nil
	}
	return p.decision(target, running, inFlight).Evict
}

func (p *matrixSwapper) decision(target string, running []string, inFlight map[string]int) solveResult {
	if !p.lastValid || p.lastTarget != target || !slices.Equal(p.lastRunning, running) || !maps.Equal(p.lastInFlight, inFlight) {
		p.lastResult = p.solver.Solve(target, running, inFlight)
		p.lastTarget = target
		p.lastRunning = slices.Clone(running)
		p.lastInFlight = maps.Clone(inFlight)
		p.lastValid = true
	}
	return p.lastResult
}

func (p *matrixSwapper) OnSwapStart(target string, running []string, inFlight map[string]int) {
	if len(running) == 0 {
		p.logger.Infof("matrix: model=%s starting (no models running)", target)
		return
	}
	result := p.decision(target, running, inFlight)
	if len(result.Evict) > 0 {
		p.logger.Infof("matrix: model=%s set=%s dsl=%q evict=%v target=%v cost=%d",
			target, result.SetName, result.DSL, result.Evict, result.TargetSet, result.TotalCost)
	} else {
		p.logger.Debugf("matrix: model=%s already running in set=%s dsl=%q", target, result.SetName, result.DSL)
	}
}
