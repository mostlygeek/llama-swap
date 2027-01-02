package router

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// newTestMatrix builds a Matrix router from supplied processes, bypassing
// NewMatrix's call to process.New.
func newTestMatrix(t *testing.T, conf config.Config, sets config.OrderedSets, evictCosts map[string]int, processes map[string]process.Process) *Matrix {
	t.Helper()
	models := make(map[string]config.ModelConfig, len(processes))
	for model := range processes {
		models[model] = config.ModelConfig{}
	}
	matrix := &config.MatrixConfig{
		EvictCosts: evictCosts,
		Sets:       sets,
	}
	if err := config.ValidateMatrix(matrix, models); err != nil {
		t.Fatalf("ValidateMatrix: %v", err)
	}

	logger := logmon.NewWriter(io.Discard)
	swapper := &matrixSwapper{
		solver: newMatrixSolver(matrix.Program(), matrix.ResolvedEvictCosts(), config.EvictionTieBreakerLexical),
		logger: logger,
	}
	base, err := newBaseRouter("matrix", conf, processes, logger, swapper)
	if err != nil {
		t.Fatalf("newBaseRouter: %v", err)
	}
	base.testProcessed = make(chan struct{}, 64)
	r := &Matrix{baseRouter: base}
	go base.run()
	t.Cleanup(func() {
		if !r.shuttingDown.Load() {
			_ = r.Shutdown(time.Second)
		}
	})
	return r
}

func baseMatrixConfig() config.Config {
	return config.Config{
		HealthCheckTimeout: 5,
		Matrix:             &config.MatrixConfig{},
	}
}

// TestMatrix_SwapEvictsConflicting verifies that loading a model triggers
// eviction of running models that are not in any shared set with it.
func TestMatrix_SwapEvictsConflicting(t *testing.T) {
	a := newFakeProcess("a")
	a.markReady()
	go a.Run(0) // park a Run goroutine so Stop has something to release

	b := newFakeProcess("b")
	b.autoReady = true

	// Two single-model sets: a and b never coexist, so loading b must evict a.
	sets := config.OrderedSets{
		{Name: "s_a", DSL: "a"},
		{Name: "s_b", DSL: "b"},
	}
	r := newTestMatrix(t, baseMatrixConfig(), sets, nil, map[string]process.Process{"a": a, "b": b})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("b"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if got := a.stopCalls.Load(); got != 1 {
		t.Errorf("a.stopCalls=%d want 1", got)
	}
	if got := b.runCalls.Load(); got != 1 {
		t.Errorf("b.runCalls=%d want 1", got)
	}
}

// TestMatrix_CoexistInSet verifies that a model is not evicted when the target
// shares a set with it (the fast path applies if the target is already ready).
func TestMatrix_CoexistInSet(t *testing.T) {
	a := newFakeProcess("a")
	a.markReady()
	go a.Run(0)

	b := newFakeProcess("b")
	b.autoReady = true

	// Both fit in s_ab, so b's swap should not stop a.
	sets := config.OrderedSets{
		{Name: "s_ab", DSL: "a & b"},
	}
	r := newTestMatrix(t, baseMatrixConfig(), sets, nil, map[string]process.Process{"a": a, "b": b})

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("b"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if got := a.stopCalls.Load(); got != 0 {
		t.Errorf("a.stopCalls=%d want 0 (coexists with b)", got)
	}
	if got := b.runCalls.Load(); got != 1 {
		t.Errorf("b.runCalls=%d want 1", got)
	}
}

// TestMatrix_CoexistingSetParallel verifies that two models that share an
// expanded set load in parallel — the solver returns empty Evict for both,
// the collision predicate clears them, and both swaps run together.
func TestMatrix_CoexistingSetParallel(t *testing.T) {
	a := newFakeProcess("a")
	pb := newFakeProcess("b")

	sets := config.OrderedSets{
		{Name: "s_ab", DSL: "a & b"},
	}
	r := newTestMatrix(t, baseMatrixConfig(), sets, nil, map[string]process.Process{"a": a, "b": pb})

	w1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		r.ServeHTTP(w1, newRequest("a"))
		close(done1)
	}()
	waitProcessed(t, r.testProcessed, 1)

	w2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		r.ServeHTTP(w2, newRequest("b"))
		close(done2)
	}()
	waitProcessed(t, r.testProcessed, 1)

	<-a.runStarted
	<-pb.runStarted

	a.markReady()
	pb.markReady()

	for i, ch := range []chan struct{}{done1, done2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("request %d did not complete", i)
		}
	}
	if got := a.stopCalls.Load(); got != 0 {
		t.Errorf("a.stopCalls=%d want 0 (coexists with b)", got)
	}
	if got := pb.stopCalls.Load(); got != 0 {
		t.Errorf("b.stopCalls=%d want 0 (coexists with a)", got)
	}
}

// TestMatrix_IncompatibleQueues verifies that the second request for a model
// that cannot coexist with the in-flight first model queues until the first
// completes, and then evicts it. This exercises the scheduler folding in-flight
// swap targets into the running set it hands the swapper.
func TestMatrix_IncompatibleQueues(t *testing.T) {
	a := newFakeProcess("a")
	pb := newFakeProcess("b")

	sets := config.OrderedSets{
		{Name: "s_a", DSL: "a"},
		{Name: "s_b", DSL: "b"},
	}
	r := newTestMatrix(t, baseMatrixConfig(), sets, nil, map[string]process.Process{"a": a, "b": pb})

	w1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		r.ServeHTTP(w1, newRequest("a"))
		close(done1)
	}()
	waitProcessed(t, r.testProcessed, 1)

	// B arrives before A transitions to StateStarting. The running set the
	// scheduler builds includes A (an in-flight swap target), so the solver
	// returns evict=[a] and collidesWith forces B to queue.
	w2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		r.ServeHTTP(w2, newRequest("b"))
		close(done2)
	}()
	waitProcessed(t, r.testProcessed, 1)

	if got := pb.runCalls.Load(); got != 0 {
		t.Errorf("b started in parallel: runCalls=%d want 0", got)
	}

	<-a.runStarted
	a.markReady()
	waitProcessed(t, r.testProcessed, 1) // swapDone(a) → b promoted, evicts a
	<-pb.runStarted
	pb.markReady()

	for i, ch := range []chan struct{}{done1, done2} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatalf("request %d did not complete", i)
		}
	}
	if got := a.stopCalls.Load(); got != 1 {
		t.Errorf("a.stopCalls=%d want 1 (b's swap must stop a)", got)
	}
}

func TestMatrix_PrefersIdleEviction(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		aBusy bool
	}{
		{name: "idle_alternative"},
		{name: "alternative_becomes_idle", aBusy: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			a := newFakeProcess("a")
			b := newFakeProcess("b")
			c := newFakeProcess("c")
			a.markReady()
			b.markReady()
			c.autoReady = true
			a.serveBlock = make(chan struct{})
			b.serveBlock = make(chan struct{})

			sets := config.OrderedSets{
				{Name: "gpu", DSL: "(a | b | c)"},
				{Name: "two", DSL: "+gpu & +gpu"},
			}
			r := newTestMatrix(t, baseMatrixConfig(), sets, map[string]int{"a": 5},
				map[string]process.Process{"a": a, "b": b, "c": c})
			releaseA := sync.OnceFunc(func() { close(a.serveBlock) })
			defer releaseA()
			defer close(b.serveBlock)

			go r.ServeHTTP(httptest.NewRecorder(), newRequest("b"))
			waitSignal(t, b.serveStarted, "b serving")
			waitProcessed(t, r.testProcessed, 1)
			if scenario.aBusy {
				go r.ServeHTTP(httptest.NewRecorder(), newRequest("a"))
				waitSignal(t, a.serveStarted, "a serving")
				waitProcessed(t, r.testProcessed, 1)
			}

			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				r.ServeHTTP(w, newRequest("c"))
				close(done)
			}()
			waitProcessed(t, r.testProcessed, 1)
			if scenario.aBusy {
				if a.stopCalls.Load() != 0 || b.stopCalls.Load() != 0 || c.runCalls.Load() != 0 {
					t.Fatal("c should queue while both running models are busy")
				}
				releaseA()
			}

			waitSignal(t, done, "c served while b remains busy")
			if w.Code != http.StatusOK || a.stopCalls.Load() != 1 || b.stopCalls.Load() != 0 {
				t.Fatalf("status=%d, a stops=%d, b stops=%d; want success and only a evicted",
					w.Code, a.stopCalls.Load(), b.stopCalls.Load())
			}
		})
	}
}

// TestMatrixSolver_TieBreakDefinitionOrder pins the solver's tie-break rule:
// when multiple candidate sets have equal eviction cost, the earlier-defined
// set wins.
func TestMatrixSolver_TieBreakDefinitionOrder(t *testing.T) {
	s := newTestMatrixSolver(t, config.OrderedSets{
		{Name: "first", DSL: "a & b"},
		{Name: "second", DSL: "a & c"},
	}, nil, "a", "b", "c")

	// No models running, request "a": both sets have cost 0 and contain a.
	// Definition order: "first" wins.
	result := s.Solve("a", nil, nil, nil)
	if result.SetName != "first" {
		t.Errorf("SetName=%q want %q", result.SetName, "first")
	}
}

// TestMatrixSolver_EvictCostsPreferred verifies that higher evict costs steer
// the solver toward a cheaper set.
func TestMatrixSolver_EvictCostsPreferred(t *testing.T) {
	// b is expensive to evict; c is cheap. Request "a" with both b and c
	// running. The solver should pick the set that keeps b.
	s := newTestMatrixSolver(t, config.OrderedSets{
		{Name: "a_with_c", DSL: "a & c"}, // would evict b (cost 10)
		{Name: "a_with_b", DSL: "a & b"}, // would evict c (cost 1)
	}, map[string]int{"b": 10, "c": 1}, "a", "b", "c")

	result := s.Solve("a", []string{"b", "c"}, nil, nil)
	if result.SetName != "a_with_b" {
		t.Errorf("SetName=%q want %q (keep expensive b)", result.SetName, "a_with_b")
	}
	if len(result.Evict) != 1 || result.Evict[0] != "c" {
		t.Errorf("Evict=%v want [c]", result.Evict)
	}
}

func newTestMatrixSolver(t *testing.T, sets config.OrderedSets, evictCosts map[string]int, modelNames ...string) *matrixSolver {
	t.Helper()
	models := make(map[string]config.ModelConfig, len(modelNames))
	for _, model := range modelNames {
		models[model] = config.ModelConfig{}
	}
	matrix := &config.MatrixConfig{
		EvictCosts: evictCosts,
		Sets:       sets,
	}
	if err := config.ValidateMatrix(matrix, models); err != nil {
		t.Fatalf("ValidateMatrix: %v", err)
	}
	return newMatrixSolver(matrix.Program(), matrix.ResolvedEvictCosts(), config.EvictionTieBreakerLexical)
}

// TestMatrixSwapper_LRUFollowsIdleAges verifies that the swapper feeds the
// idle source into the solver, that the decision follows the idlest model,
// and that lru decisions are not cached: when idle ages move, the decision
// moves with them.
func TestMatrixSwapper_LRUFollowsIdleAges(t *testing.T) {
	models := map[string]config.ModelConfig{"t": {}, "a": {}, "b": {}, "c": {}}
	matrix := &config.MatrixConfig{
		Sets: config.OrderedSets{
			{Name: "pool", DSL: "(t | a | b | c)"},
			{Name: "all", DSL: "+pool & +pool & +pool"},
		},
	}
	if err := config.ValidateMatrix(matrix, models); err != nil {
		t.Fatalf("ValidateMatrix: %v", err)
	}
	idles := map[string]time.Duration{"a": 10 * time.Minute, "b": time.Hour, "c": time.Minute}
	consults := 0
	sw := &matrixSwapper{
		solver: newMatrixSolver(matrix.Program(), matrix.ResolvedEvictCosts(), config.EvictionTieBreakerLRU),
		idleOf: func(id string, _ time.Time) time.Duration {
			consults++
			return idles[id]
		},
	}

	if evict := sw.EvictionFor("t", []string{"a", "b", "c"}, nil); len(evict) != 1 || evict[0] != "b" {
		t.Fatalf("Evict=%v want [b] (longest idle)", evict)
	}
	first := consults

	// The same decision inputs are not reused under lru: the idle source is
	// consulted again. The stored result exists for the OnSwapStart log,
	// not for later decisions — idle ages advance with time and are not
	// part of any cache key.
	if evict := sw.EvictionFor("t", []string{"a", "b", "c"}, nil); len(evict) != 1 || evict[0] != "b" {
		t.Fatalf("Evict=%v want [b] again", evict)
	}
	if consults == first {
		t.Fatal("lru decisions must not be reused across EvictionFor calls")
	}

	// a becomes idlest; the next decision must follow.
	idles["a"] = 2 * time.Hour
	if evict := sw.EvictionFor("t", []string{"a", "b", "c"}, nil); len(evict) != 1 || evict[0] != "a" {
		t.Fatalf("Evict=%v want [a] after idle ages changed", evict)
	}
}

// TestMatrixSwapper_ONSwapStartLogsCommittedVictims verifies that the
// decision log names the victims the scheduler actually committed. The
// scheduler calls EvictionFor and then OnSwapStart with the same inputs;
// between the two calls process state can change (a request completes, a
// model becomes ready), and under lru a re-solve would see the advanced
// idle ages and could name different victims than the models really being
// stopped.
func TestMatrixSwapper_ONSwapStartLogsCommittedVictims(t *testing.T) {
	models := map[string]config.ModelConfig{"t": {}, "a": {}, "b": {}, "c": {}}
	matrix := &config.MatrixConfig{
		Sets: config.OrderedSets{
			{Name: "pool", DSL: "(t | a | b | c)"},
			{Name: "all", DSL: "+pool & +pool & +pool"},
		},
	}
	if err := config.ValidateMatrix(matrix, models); err != nil {
		t.Fatalf("ValidateMatrix: %v", err)
	}
	idles := map[string]time.Duration{"a": 10 * time.Minute, "b": time.Hour, "c": time.Minute}
	var logBuf bytes.Buffer
	sw := &matrixSwapper{
		solver: newMatrixSolver(matrix.Program(), matrix.ResolvedEvictCosts(), config.EvictionTieBreakerLRU),
		idleOf: func(id string, _ time.Time) time.Duration { return idles[id] },
		logger: logmon.NewWriter(&logBuf),
	}

	// The committed decision evicts b (idlest at decision time).
	evict := sw.EvictionFor("t", []string{"a", "b", "c"}, nil)
	if len(evict) != 1 || evict[0] != "b" {
		t.Fatalf("Evict=%v want [b]", evict)
	}

	// a becomes idlest: a re-solve would name a different victim. The
	// scheduler, however, is stopping the models in the committed list.
	idles["a"] = 2 * time.Hour

	sw.OnSwapStart("t", []string{"a", "b", "c"}, nil)

	if got := sw.lastResult.Evict; len(got) != 1 || got[0] != "b" {
		t.Fatalf("lastResult.Evict=%v after OnSwapStart, want the committed [b]", got)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "evict=[b]") {
		t.Fatalf("decision log %q does not name the committed victim b", logged)
	}
	if strings.Contains(logged, "evict=[a]") {
		t.Fatalf("decision log %q names a victim the scheduler never stopped", logged)
	}
}

// TestMatrixSwapper_LexicalCachesDecision verifies that the historical
// (target, running, in-flight) decision cache still applies in lexical
// mode.
func TestMatrixSwapper_LexicalCachesDecision(t *testing.T) {
	models := map[string]config.ModelConfig{"a": {}, "b": {}}
	matrix := &config.MatrixConfig{
		Sets: config.OrderedSets{{Name: "pair", DSL: "a & b"}},
	}
	if err := config.ValidateMatrix(matrix, models); err != nil {
		t.Fatalf("ValidateMatrix: %v", err)
	}
	sw := &matrixSwapper{
		solver: newMatrixSolver(matrix.Program(), matrix.ResolvedEvictCosts(), config.EvictionTieBreakerLexical),
	}
	sw.EvictionFor("a", []string{"b"}, nil)
	if !sw.lastValid {
		t.Fatal("lexical decisions should be cached")
	}
	if evict := sw.EvictionFor("a", []string{"b"}, nil); evict != nil {
		t.Fatalf("Evict=%v want none (a and b may run together)", evict)
	}
}

// TestMatrixSwapper_IdleAgesSkipsBusyAndNonIdle verifies the idle map the
// swapper hands the solver: a model serving a request is not idle however
// old its baseline, and a model whose idle source reports zero (not ready,
// or baseline never set — a loading model's baseline is the epoch) is left
// out entirely, so lru never prefers it over a genuinely idle model.
func TestMatrixSwapper_IdleAgesSkipsBusyAndNonIdle(t *testing.T) {
	idles := map[string]time.Duration{
		"ready":   30 * time.Minute,
		"loading": 0, // not ready: the idle source reports zero
		"busy":    2 * time.Hour,
	}
	sw := &matrixSwapper{
		solver: newMatrixSolver(nil, nil, config.EvictionTieBreakerLRU),
		idleOf: func(id string, _ time.Time) time.Duration { return idles[id] },
	}
	inFlight := map[string]int{"busy": 1}

	idle := sw.idleAges([]string{"ready", "loading", "busy"}, inFlight)
	if len(idle) != 1 {
		t.Fatalf("idleAges=%v want only the ready, unbusy model", idle)
	}
	if got := idle["ready"]; got != 30*time.Minute {
		t.Fatalf("idle[ready]=%v want 30m", got)
	}
}

// TestMatrixSwapper_IdleAgesShareOneTimestamp verifies that one decision
// measures every model's idle window against a single captured instant,
// rather than sampling time separately per model: the ages must be
// mutually consistent so the lru comparison is a pure function of the
// models' baselines.
func TestMatrixSwapper_IdleAgesShareOneTimestamp(t *testing.T) {
	var stamps []time.Time
	sw := &matrixSwapper{
		solver: newMatrixSolver(nil, nil, config.EvictionTieBreakerLRU),
		idleOf: func(id string, now time.Time) time.Duration {
			stamps = append(stamps, now)
			return time.Hour
		},
	}
	sw.idleAges([]string{"a", "b", "c"}, nil)
	if len(stamps) != 3 {
		t.Fatalf("idleOf consulted %d times, want 3", len(stamps))
	}
	for _, s := range stamps[1:] {
		if !s.Equal(stamps[0]) {
			t.Fatalf("idle ages sampled against different instants: %v vs %v", stamps[0], s)
		}
	}
}
