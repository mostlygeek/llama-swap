package matrix

import (
	"reflect"
	"testing"
	"time"
)

// newTieBreakerProgram builds a budget-3 matrix over models t, a, b, and c:
// requesting t with a, b, and c running must evict exactly one of the three.
// Eviction costs are supplied per Solve call via SolveOptions.
func newTieBreakerProgram(t *testing.T) *Program {
	t.Helper()
	p, err := Compile([]Definition{
		{Name: "pool", DSL: "(t | a | b | c)"},
		{Name: "all", DSL: "+pool & +pool & +pool"},
	}, func(ident string) (string, bool) { return ident, true }, nil)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return p
}

// In lexical mode (the default, including the empty string) the first
// equal-cost candidate in definition order wins; idle data is ignored.
func TestProgram_SolveTieBreakerLexical(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		Idle: map[string]time.Duration{"a": time.Hour},
	})
	if !reflect.DeepEqual(result.Evict, []string{"c"}) {
		t.Fatalf("Evict=%v want [c] (lexical first-candidate wins, idle ignored)", result.Evict)
	}
}

// In lru mode the candidate evicting the longest-idle model wins.
func TestProgram_SolveTieBreakerLRUEvictsIdlest(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		Idle: map[string]time.Duration{
			"a": 10 * time.Minute,
			"b": time.Hour,
			"c": time.Minute,
		},
	})
	if !reflect.DeepEqual(result.Evict, []string{"b"}) {
		t.Fatalf("Evict=%v want [b] (longest idle)", result.Evict)
	}
}

// Cost dominates idle: an expensive model is never evicted in favour of
// a cheaper one, no matter how idle it is.
func TestProgram_SolveTieBreakerLRUCostDominatesIdle(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		EvictCosts: map[string]int{"c": 10},
		Idle: map[string]time.Duration{
			"a": 10 * time.Minute,
			"b": time.Minute,
			"c": 2 * time.Hour, // idlest, but costs 10 to evict
		},
	})
	if !reflect.DeepEqual(result.Evict, []string{"a"}) {
		t.Fatalf("Evict=%v want [a] (cheapest cost wins; among cost-1 candidates the idlest, a, is evicted)", result.Evict)
	}
}

// When idle times are equal, the residual tie falls back to definition
// order, keeping outcomes deterministic.
func TestProgram_SolveTieBreakerLRUResidualTie(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		Idle: map[string]time.Duration{
			"a": 5 * time.Minute,
			"b": 5 * time.Minute,
			"c": time.Minute,
		},
	})
	if !reflect.DeepEqual(result.Evict, []string{"b"}) {
		t.Fatalf("Evict=%v want [b] (first of the equal-idle pair in definition order)", result.Evict)
	}
}

// Cost dominance holds regardless of candidate order: a later candidate
// that evicts the most idle model must not win over an earlier cheaper
// one on idle age alone (the program's evaluation order visits the
// evict-a candidate last, so under an unguarded idle comparison the
// expensive a would have stolen the decision from b).
func TestProgram_SolveTieBreakerLRUCostBeatsIdleAcrossOrder(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		EvictCosts: map[string]int{"a": 10},
		Idle: map[string]time.Duration{
			"a": 2 * time.Hour, // idlest, but costs 10 to evict
			"b": 10 * time.Minute,
			"c": time.Minute,
		},
	})
	if !reflect.DeepEqual(result.Evict, []string{"b"}) {
		t.Fatalf("Evict=%v want [b] (cost dominates idle across candidate order)", result.Evict)
	}
}

// A running model missing from the idle map is treated as idle for zero.
func TestProgram_SolveTieBreakerLRUUnknownIdleIsZero(t *testing.T) {
	p := newTieBreakerProgram(t)
	result := p.Solve("t", []string{"a", "b", "c"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		Idle:       map[string]time.Duration{"a": time.Hour},
	})
	if !reflect.DeepEqual(result.Evict, []string{"a"}) {
		t.Fatalf("Evict=%v want [a] (b and c have no idle data and rank zero)", result.Evict)
	}
}

// A model with requests in flight is serving, not idle: it contributes
// zero idle time however old its baseline. The rule only decides when
// every candidate must evict a busy model — otherwise the plan-level
// keepsBusy preference settles it first — and the candidates must evict
// different busy models: a shared one shifts every candidate's rank
// equally and can never flip anything.
//
// Here d (busy, 5m baseline) is in no set, so every candidate evicts it,
// and a — the oldest baseline of all — is busy too. Without the busy-age
// rule the candidate evicting a wins on its 2h baseline; with it, the
// candidate turning over the genuinely idlest model (b, 10m) wins.
func TestProgram_SolveTieBreakerLRUBusyContributesZeroIdle(t *testing.T) {
	p, err := Compile([]Definition{
		{Name: "pool", DSL: "(t | a | b | c)"},
		{Name: "all", DSL: "+pool & +pool & +pool"},
	}, func(ident string) (string, bool) { return ident, true }, nil)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	result := p.Solve("t", []string{"a", "b", "c", "d"}, SolveOptions{
		TieBreaker: TieBreakerLRU,
		InFlight:   map[string]int{"a": 1, "d": 1},
		Idle: map[string]time.Duration{
			"a": 2 * time.Hour, // busy: serving, contributes zero
			"b": 10 * time.Minute,
			"c": time.Minute,
			// d: busy, no idle data
		},
	})
	// Every candidate keeps t plus two of {a, b, c} and evicts two (cost
	// tie); all evict busy d (keepsBusy tie). The idle rank decides: the
	// candidate keeping b and c wins over the one keeping a (busy, 2h
	// baseline ranks zero).
	if !reflect.DeepEqual(result.Evict, []string{"b", "d"}) {
		t.Fatalf("Evict=%v want [b d] (a's busy 2h baseline must not win the idle rank; b is the genuinely idlest)", result.Evict)
	}
}

// Referenced sets are evaluated before their referrers, so the lexical
// winner is not simply the first-defined set: beta (defined first)
// references gamma, and gamma's candidate — evicting a — wins the cost
// tie against beta's own branch (which would evict b).
func TestProgram_SolveLexicalEvaluatesReferencedSetsFirst(t *testing.T) {
	p, err := Compile([]Definition{
		{Name: "beta", DSL: "(t & a) | +gamma"},
		{Name: "gamma", DSL: "(t & b)"},
	}, func(ident string) (string, bool) { return ident, true }, nil)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	result := p.Solve("t", []string{"a", "b"}, SolveOptions{})
	if result.SetName != "gamma" || !reflect.DeepEqual(result.Evict, []string{"a"}) {
		t.Fatalf("Solve = set %q evict %v, want gamma evicting [a]: referenced sets are evaluated before their referrers, despite beta being defined first",
			result.SetName, result.Evict)
	}
}
