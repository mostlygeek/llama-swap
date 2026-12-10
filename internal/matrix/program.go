package matrix

import (
	"fmt"
	"sort"
	"time"
)

// OrphanSetName is the reserved reference target for automatic orphan models.
const OrphanSetName = "auto:orphans"

// Definition is one named matrix DSL expression.
type Definition struct {
	Name string
	DSL  string
}

// Resolver maps a DSL identifier to a real model name.
type Resolver func(string) (string, bool)

type compiledSet struct {
	name string
	dsl  string
	root *node
	// support has a bit for every model reachable in this set's expression,
	// using the program-wide modelBits registry. A query whose required
	// models are not all in support can skip evaluating this set entirely.
	support bitMask
}

// Program is an immutable, compiled matrix DSL program.
type Program struct {
	sets         []compiledSet
	modelBits    map[string]int
	words        int
	orphanModels []string
	orphanMode   string
}

// Decision describes the selected matrix set and the running models it evicts.
type Decision struct {
	Evict     []string
	TargetSet []string
	SetName   string
	DSL       string
	TotalCost int
}

// Compile parses, validates, resolves, and links an ordered collection of DSL
// definitions without expanding their Cartesian products.
func Compile(definitions []Definition, resolve Resolver, allModels []string) (*Program, error) {
	if len(definitions) == 0 {
		return nil, fmt.Errorf("matrix must define at least one set")
	}

	roots := make(map[string]*node, len(definitions))
	dslByName := make(map[string]string, len(definitions))
	deps := make(map[string][]string, len(definitions))
	setNames := make(map[string]bool, len(definitions))
	for _, definition := range definitions {
		setNames[definition.Name] = true
	}

	seenModels := make(map[string]bool)
	orphansReferenced := false
	for _, definition := range definitions {
		root, err := parseDSL(definition.DSL)
		if err != nil {
			return nil, fmt.Errorf("set %q: %w", definition.Name, err)
		}

		var refs []string
		seenRefs := make(map[string]bool)
		if err := walk(root, func(n *node) error {
			switch n.kind {
			case nodeLeaf:
				model, ok := resolve(n.name)
				if !ok {
					return fmt.Errorf("set %q: unknown var or model %q", definition.Name, n.name)
				}
				n.name = model
				seenModels[model] = true
			case nodeRef:
				if n.name == OrphanSetName {
					orphansReferenced = true
				}
				if n.name != OrphanSetName || setNames[OrphanSetName] {
					if !setNames[n.name] {
						return fmt.Errorf("set %q references undefined set %q", definition.Name, n.name)
					}
				}
				if !seenRefs[n.name] {
					seenRefs[n.name] = true
					refs = append(refs, n.name)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}

		roots[definition.Name] = root
		dslByName[definition.Name] = definition.DSL
		deps[definition.Name] = refs
	}

	program := &Program{}
	// Orphan membership must be computed from resolved user-authored leaves,
	// before any other automatic sets are synthesized. Keep this phase outside
	// reference walks: it registers at most one shared root per Compile call.
	// Future automatic-set registration must not replace OrphanSetName.
	if orphansReferenced {
		if setNames[OrphanSetName] {
			program.orphanMode = "user-defined"
		} else {
			orphans := make([]string, 0, len(allModels))
			for _, model := range allModels {
				if !seenModels[model] {
					orphans = append(orphans, model)
				}
			}
			sort.Strings(orphans)
			setNames[OrphanSetName] = true
			deps[OrphanSetName] = nil
			roots[OrphanSetName] = buildModelSet(orphans)
			if len(orphans) == 0 {
				program.orphanMode = "empty"
			} else {
				program.orphanModels = orphans
				program.orphanMode = "synthesized"
			}
		}
	}

	order, err := topologicalOrder(definitions, deps)
	if err != nil {
		return nil, err
	}

	if orphansReferenced {
		for _, name := range order {
			roots[name] = simplifyEmptyRefs(roots[name], roots)
		}
	}
	for _, root := range roots {
		if err := walk(root, func(n *node) error {
			if n.kind == nodeRef {
				n.ref = roots[n.name]
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	sets := make([]compiledSet, 0, len(order))
	for _, name := range order {
		if name == OrphanSetName && (program.orphanMode == "synthesized" || program.orphanMode == "empty") {
			continue
		}
		sets = append(sets, compiledSet{
			name: name,
			dsl:  dslByName[name],
			root: roots[name],
		})
	}

	program.sets = sets
	program.computeSupport()
	return program, nil
}

// buildModelSet constructs alternatives from already-resolved model IDs without
// parsing DSL or changing the input slice. Membership, reference registration,
// and the treatment of empty sets belong to the caller.
func buildModelSet(models []string) *node {
	if len(models) == 0 {
		return &node{kind: nodeEmpty}
	}
	models = append([]string(nil), models...)
	sort.Strings(models)
	children := make([]*node, len(models))
	for i, model := range models {
		children[i] = &node{kind: nodeLeaf, name: model}
	}
	return &node{kind: nodeOr, children: children}
}

// computeSupport builds the program-wide model registry and, for each set, a
// bitmask of every model its expression can mention. Support is a union over
// all leaves reachable through AND, OR, and references.
func (p *Program) computeSupport() {
	memo := make(map[*node]map[string]bool)
	var collect func(n *node) map[string]bool
	collect = func(n *node) map[string]bool {
		if models, ok := memo[n]; ok {
			return models
		}
		var models map[string]bool
		switch n.kind {
		case nodeLeaf:
			models = map[string]bool{n.name: true}
		case nodeRef:
			models = collect(n.ref)
		case nodeEmpty:
			models = make(map[string]bool)
		default:
			models = make(map[string]bool)
			for _, child := range n.children {
				for model := range collect(child) {
					models[model] = true
				}
			}
		}
		memo[n] = models
		return models
	}

	p.modelBits = make(map[string]int)
	setModels := make([]map[string]bool, len(p.sets))
	for i := range p.sets {
		setModels[i] = collect(p.sets[i].root)
		for model := range setModels[i] {
			if _, ok := p.modelBits[model]; !ok {
				p.modelBits[model] = len(p.modelBits)
			}
		}
	}

	p.words = (len(p.modelBits) + 63) / 64
	for i := range p.sets {
		support := make(bitMask, p.words)
		for model := range setModels[i] {
			bit := p.modelBits[model]
			support[bit/64] |= uint64(1) << uint(bit%64)
		}
		p.sets[i].support = support
	}
}

// supportsAll reports whether every model can appear in the set's expression.
// A set that fails this check can never produce a matching state for a query
// requiring those models.
func (p *Program) supportsAll(set *compiledSet, models []string) bool {
	for _, model := range models {
		bit, ok := p.modelBits[model]
		if !ok || !set.support.has(bit) {
			return false
		}
	}
	return true
}

func simplifyEmptyRefs(root *node, roots map[string]*node) *node {
	if root.kind == nodeRef {
		if target, ok := roots[root.name]; ok && target.kind == nodeEmpty {
			return &node{kind: nodeEmpty}
		}
		return root
	}
	if root.kind == nodeLeaf || root.kind == nodeEmpty {
		return root
	}

	children := root.children[:0]
	for _, child := range root.children {
		child = simplifyEmptyRefs(child, roots)
		if child.kind == nodeEmpty {
			continue
		}
		children = append(children, child)
	}
	root.children = children
	if len(children) == 0 {
		return &node{kind: nodeEmpty}
	}
	if len(children) == 1 {
		return children[0]
	}
	return root
}

// SynthesizedOrphans reports the opt-in +auto:orphans compilation result.
func (p *Program) SynthesizedOrphans() ([]string, string) {
	return append([]string(nil), p.orphanModels...), p.orphanMode
}

func topologicalOrder(definitions []Definition, deps map[string][]string) ([]string, error) {
	state := make(map[string]int, len(definitions))
	order := make([]string, 0, len(definitions))

	var visit func(string) error
	visit = func(name string) error {
		switch state[name] {
		case 1:
			return fmt.Errorf("circular reference detected involving set %q", name)
		case 2:
			return nil
		}
		state[name] = 1
		for _, dependency := range deps[name] {
			if err := visit(dependency); err != nil {
				return err
			}
		}
		state[name] = 2
		order = append(order, name)
		return nil
	}

	for _, definition := range definitions {
		if state[definition.Name] == 0 {
			if err := visit(definition.Name); err != nil {
				return nil, err
			}
		}
	}
	return order, nil
}

// Tie-breaker policies for candidates that tie on the two ranking keys:
// keeping every busy model running, then eviction cost. The tie-breaker
// only orders candidates that tie on both.
const (
	// TieBreakerLexical keeps the first candidate in evaluation order —
	// dependencies are evaluated before their referrers, which can pull
	// a later-defined set ahead of earlier, unrelated ones. This is the
	// historical behaviour and the default.
	TieBreakerLexical = "lexical"
	// TieBreakerLRU prefers the equal-cost candidate that evicts the
	// longest-idle running model.
	TieBreakerLRU = "lru"
)

// SolveOptions configures one Solve call.
type SolveOptions struct {
	// EvictCosts is the relative cost of evicting a running model; models
	// not listed cost 1.
	EvictCosts map[string]int
	// InFlight is the number of requests each running model is currently
	// serving. Sets that keep every in-service model running are preferred
	// over all others.
	InFlight map[string]int
	// TieBreaker selects the policy for equal-cost candidates
	// (TieBreakerLexical or TieBreakerLRU; the empty string behaves as
	// lexical).
	TieBreaker string
	// Idle holds how long each running model has gone without finishing a
	// request. It is consulted only when TieBreaker is TieBreakerLRU; a
	// model absent from the map is treated as idle for zero, and a model
	// with requests in flight always contributes zero idle time — it is
	// serving, not idle, however old its baseline is.
	Idle map[string]time.Duration
}

// Solve prefers sets that retain every running model serving a
// request. Among those sets, or if none qualify, it minimizes eviction
// cost. Equal-cost candidates are ordered by opts.TieBreaker: lexical
// (the default) keeps the first in evaluation order (referenced sets are
// evaluated before their referrers); lru prefers the
// candidate that evicts the longest-idle running model. A candidate
// evicting nothing ranks zero idle, so zero-cost ties keep the lexical
// winner.
func (p *Program) Solve(target string, running []string, opts SolveOptions) Decision {
	if contains(running, target) {
		setName, dsl := p.findContaining(running)
		return Decision{
			TargetSet: running,
			SetName:   setName,
			DSL:       dsl,
		}
	}

	relevant := make([]string, 0, len(running)+1)
	relevant = append(relevant, target)
	relevant = append(relevant, running...)
	evaluator := newEvaluator(relevant)
	targetBit := evaluator.modelBits[target]

	// Skip every set when the target appears in no set's expression.
	globalTargetBit, targetKnown := p.modelBits[target]

	lru := opts.TieBreaker == TieBreakerLRU
	var bestCost int
	var bestKeepsBusy bool
	var bestIdleRank time.Duration
	var bestSet *compiledSet
	var bestState projectedState
	for i := range p.sets {
		set := &p.sets[i]
		if !targetKnown || !set.support.has(globalTargetBit) {
			continue
		}
		for _, state := range evaluator.evaluate(set.root) {
			if !state.mask.has(targetBit) {
				continue
			}

			cost := 0
			keepsBusy := true
			idleRank := time.Duration(0)
			for _, model := range running {
				if !state.mask.has(evaluator.modelBits[model]) {
					cost += evictionCost(opts.EvictCosts, model)
					busy := opts.InFlight[model] > 0
					keepsBusy = keepsBusy && !busy
					// The idle rank of a candidate is the longest idle time
					// among the models it evicts. A busy model contributes
					// zero: it is serving, not idle.
					if lru && !busy && opts.Idle[model] > idleRank {
						idleRank = opts.Idle[model]
					}
				}
			}
			better := false
			switch {
			case bestSet == nil:
				better = true
			case keepsBusy && !bestKeepsBusy:
				better = true
			case keepsBusy == bestKeepsBusy && cost < bestCost:
				better = true
			case lru && keepsBusy == bestKeepsBusy && cost == bestCost && idleRank > bestIdleRank:
				// Cost precedes idle: a more expensive candidate never
				// wins on idle age alone. Only equal-cost candidates
				// compare by idle. A strict comparison keeps the first
				// candidate on a residual tie, so outcomes stay
				// deterministic.
				better = true
			}
			if better {
				bestCost = cost
				bestKeepsBusy = keepsBusy
				bestIdleRank = idleRank
				bestSet = set
				bestState = state
			}
		}
	}

	if bestSet == nil {
		return Decision{
			Evict:     append([]string(nil), running...),
			TargetSet: []string{target},
		}
	}

	var evict []string
	for _, model := range running {
		if !bestState.mask.has(evaluator.modelBits[model]) {
			evict = append(evict, model)
		}
	}
	return Decision{
		Evict:     evict,
		TargetSet: flattenWitness(bestState.witness),
		SetName:   bestSet.name,
		DSL:       bestSet.dsl,
		TotalCost: bestCost,
	}
}

// CanContainAll reports whether one generated set contains every supplied model.
func (p *Program) CanContainAll(models []string) bool {
	if len(models) == 0 {
		return true
	}

	evaluator := newEvaluator(models)
	required := evaluator.fullMask()
	for i := range p.sets {
		set := &p.sets[i]
		if !p.supportsAll(set, models) {
			continue
		}
		for _, state := range evaluator.evaluate(set.root) {
			if required.subsetOf(state.mask) {
				return true
			}
		}
	}
	return false
}

func (p *Program) findContaining(models []string) (string, string) {
	if len(models) == 0 {
		return "", ""
	}

	evaluator := newEvaluator(models)
	required := evaluator.fullMask()
	for i := range p.sets {
		set := &p.sets[i]
		if !p.supportsAll(set, models) {
			continue
		}
		for _, state := range evaluator.evaluate(set.root) {
			if required.subsetOf(state.mask) {
				return set.name, set.dsl
			}
		}
	}
	return "", ""
}

func evictionCost(costs map[string]int, model string) int {
	if cost, ok := costs[model]; ok {
		return cost
	}
	return 1
}

func contains(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

type bitMask []uint64

func (m bitMask) has(bit int) bool {
	return m[bit/64]&(uint64(1)<<uint(bit%64)) != 0
}

func (m bitMask) subsetOf(other bitMask) bool {
	for i := range m {
		if m[i]&^other[i] != 0 {
			return false
		}
	}
	return true
}

func unionMask(left, right bitMask) bitMask {
	result := make(bitMask, len(left))
	for i := range left {
		result[i] = left[i] | right[i]
	}
	return result
}

type witness struct {
	model string
	left  *witness
	right *witness
}

type projectedState struct {
	mask    bitMask
	witness *witness
}

type evaluator struct {
	modelBits map[string]int
	words     int
	memo      map[*node][]projectedState
}

// evaluator projects every DSL combination onto the models relevant to one
// query. Choices that differ only by non-running models collapse to one state.
func newEvaluator(relevant []string) *evaluator {
	modelBits := make(map[string]int, len(relevant))
	for _, model := range relevant {
		if _, exists := modelBits[model]; !exists {
			modelBits[model] = len(modelBits)
		}
	}
	return &evaluator{
		modelBits: modelBits,
		words:     (len(modelBits) + 63) / 64,
		memo:      make(map[*node][]projectedState),
	}
}

func (e *evaluator) fullMask() bitMask {
	mask := make(bitMask, e.words)
	for bit := range len(e.modelBits) {
		mask[bit/64] |= uint64(1) << uint(bit%64)
	}
	return mask
}

func (e *evaluator) evaluate(root *node) []projectedState {
	if states, ok := e.memo[root]; ok {
		return states
	}

	var states []projectedState
	switch root.kind {
	case nodeEmpty:
		states = nil
	case nodeLeaf:
		mask := make(bitMask, e.words)
		if bit, relevant := e.modelBits[root.name]; relevant {
			mask[bit/64] |= uint64(1) << uint(bit%64)
		}
		states = []projectedState{{
			mask:    mask,
			witness: &witness{model: root.name},
		}}
	case nodeRef:
		states = e.evaluate(root.ref)
	case nodeOr:
		for _, child := range root.children {
			for _, state := range e.evaluate(child) {
				states = addToFrontier(states, state)
			}
		}
	case nodeAnd:
		// Combining projected masks computes the same union as the full
		// Cartesian product, while addToFrontier removes choices that cannot
		// affect this query before the next child is processed.
		states = []projectedState{{mask: make(bitMask, e.words)}}
		for _, child := range root.children {
			var combined []projectedState
			for _, left := range states {
				for _, right := range e.evaluate(child) {
					state := projectedState{
						mask: unionMask(left.mask, right.mask),
						witness: &witness{
							left:  left.witness,
							right: right.witness,
						},
					}
					combined = addToFrontier(combined, state)
				}
			}
			states = combined
		}
	}

	e.memo[root] = states
	return states
}

func addToFrontier(states []projectedState, candidate projectedState) []projectedState {
	// Every relevant bit is either required or has a positive eviction cost.
	// A superset can therefore replace a subset without changing the optimum.
	for _, state := range states {
		if candidate.mask.subsetOf(state.mask) {
			return states
		}
	}

	kept := states[:0]
	for _, state := range states {
		if !state.mask.subsetOf(candidate.mask) {
			kept = append(kept, state)
		}
	}
	return append(kept, candidate)
}

func flattenWitness(root *witness) []string {
	seen := make(map[string]bool)
	var models []string
	var visit func(*witness)
	visit = func(current *witness) {
		if current == nil {
			return
		}
		if current.model != "" && !seen[current.model] {
			seen[current.model] = true
			models = append(models, current.model)
		}
		visit(current.left)
		visit(current.right)
	}
	visit(root)
	sort.Strings(models)
	return models
}
