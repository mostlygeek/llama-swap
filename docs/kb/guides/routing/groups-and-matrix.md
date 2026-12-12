---
title: Running several models at once with groups, matrix and capacity
summary: Choosing between group, matrix and capacity routers, and how each decides what gets unloaded.
category: guides
tags: [routing, groups, matrix, capacity, concurrency, swap, vram, memory]
config_keys: [routing, routing.router.use, routing.router.settings.groups, routing.router.settings.matrix, routing.router.settings.matrix.eviction_tiebreaker, routing.router.settings.capacity.pools, models.*.capacities, models.*.evict_cost, routing.scheduler.settings.fifo.priority]
updated: 2026-12-10
---

# Running several models at once: groups, matrix and capacity

Out of the box llama-swap runs one model at a time. The `routing` section
changes that. There are three engines and you pick one:

```yaml
routing:
  router:
    use: group     # or: matrix, capacity
```

## `group` — the default, simpler

You define named groups of models and set two flags per group.

```yaml
routing:
  router:
    use: group
    settings:
      groups:
        # default behaviour: one model at a time, instance-wide
        main:
          swap: true         # only one member runs at a time
          exclusive: true    # running a member unloads every other group
          members: [llama, qwen]

        # these three run together, but any other group evicts them
        small:
          swap: false        # all members can be loaded at once
          exclusive: false   # loading one doesn't unload other groups
          members: [embeddings, reranker, whisper]

        # never unloaded by anything else
        forever:
          persistent: true
          swap: false
          exclusive: false
          members: [always-on-embeddings]
```

The three flags:

- **`swap`** (default `true`) — how members behave among *themselves*. `true`
  means one at a time; `false` means they all coexist.
- **`exclusive`** (default `true`) — how the group affects *other* groups.
  `true` means loading a member unloads everything else.
- **`persistent`** (default `false`) — other groups can never unload this one.

**A model can belong to only one group**, and every member must be a real model
ID.

The classic setup is one exclusive group for the big LLMs and one non-exclusive
group for small always-useful models like embeddings and rerankers.

## `matrix` — more work, far more flexible

The matrix router takes a list of model combinations that are allowed to run
concurrently and solves for the cheapest way to satisfy each request.

```yaml
routing:
  router:
    use: matrix
    settings:
      matrix:
        vars:
          g: gemma-model
          q: qwen-model
          v: voxtral-model

        evict_costs:
          v: 50              # vLLM, slow cold start — avoid evicting
          llama-70B: 30

        sets:
          standard:    "(g | q) & v"
          creative:    "(g | q) & stable-diffusion"
          full:        "llama-70B"
```

`sets` values are expressions:

| operator | meaning |
| --- | --- |
| `&` | AND — these run together |
| `\|` | OR — alternatives |
| `()` | grouping |
| `+name` | inline another set's expression |

`"(g \| q) & v"` expands to `[gemma, voxtral]` and `[qwen, voxtral]`.
Parenthesize mixed expressions so their intended capacity rule is obvious, and
test every requested combination: an expression that excludes a needed set can
make the router evict a model unexpectedly.

How the solver works when a request for model X arrives:

1. If X is already running, forward the request.
2. Otherwise collect every set containing X.
3. For each set, sum the `evict_costs` of running models *not* in that set.
4. Prefer sets that keep every running model with requests in flight. Pick the
   lowest-cost set among those, or among all candidates if none qualify. Break
   ties by `eviction_tiebreaker` (evaluation order by default).
5. If the chosen set requires a busy model to stop, queue X and retry when a
   model finishes its remaining requests. Otherwise evict the models outside
   the set, start X, and forward the request.

Two things worth internalising:

- **Subsets are permitted.** A set `[a, b, c]` also allows `[a, b]`, `[a]` and
  so on. Only the requested model is started; the rest are not preloaded.
- **A model in no set can only run alone.**

`evict_costs` (default 1) is how you express "this one is painful to reload".
Give slow cold-starting backends a high cost.

### Choosing which model to evict (`eviction_tiebreaker`)

`evict_costs` orders candidates by how much eviction would hurt. When two
candidates score **exactly the same cost** — the common case when costs are
not configured, since most models default to 1 — the solver still has to pick
one. `eviction_tiebreaker` chooses how; it lives under `routing.router.settings.matrix`:

```yaml
routing:
  router:
    use: matrix
    settings:
      matrix:
        eviction_tiebreaker: lru   # default: lexical
        sets:
          llms: (gemma-model | qwen-model)
```

- **`lexical`** (default): the first equal-cost candidate in evaluation
  order wins. Evaluation order is not definition order: the compiler
  walks the definitions depth-first, visiting each set's dependencies
  before the set itself, so a referenced set is always evaluated before
  its referrer. The walk can pull a later-defined set ahead of earlier,
  unrelated ones: with sets `A`, `B`, `C` defined in that order and `A`
  referencing `C`, the evaluation order is `C`, `A`, `B` — `C` wins a
  tie against `B` even though `B` was defined first. The outcome is
  deterministic; if you never set the key, nothing changes.
- **`lru`**: the candidate that evicts the **longest-idle** model wins
  (idle = time since the model became ready or last finished a request). A
  cost tie between evicting a model idle for an hour and one idle for a
  minute evicts the hour-old one, so the model you just used stays warm.

Busy-model protection outranks cost: choosing between evicting a busy
model at cost 1 and an idle model at cost 10, the solver evicts the idle
one — cost is compared only among candidates that keep every busy model
running (step 4), and a request that would have to stop one is queued
until it finishes (step 5). Lru cannot override either comparison: it
orders candidates only after busy preference and cost tie. A model with
requests in flight contributes zero idle time to the ranking, however old
its baseline — it is serving, not idle — and that zero only matters in the
residual case where every candidate must evict a busy model.

Models that are still loading are never idle either — their baseline starts
when they become ready. When idle times are also equal, the decision falls
back to evaluation order, so outcomes stay deterministic either way.

This setting applies to the matrix router only: the group router evicts its
whole swap set (no equal-cost choices), and capacity has its own tie-break
rules.

When you deploy the head end with the kubeswap Helm chart, the chart's
`config.matrix` values can *generate* this whole section from the model
roster instead of you writing the DSL (see the `guides/tools/kubeswap`
article's matrix-builder section); hand-written routing and the builder are
mutually exclusive.

### Use `+auto:orphans` for the models that no set names

A leaf is a model ID or a var in a set expression. The reserved reference
`+auto:orphans` includes each model that is not a leaf in your sets. llama-swap
changes a var to its model ID before this test. A reference such as `+base` is
not a leaf and adds no models.

The name of the set is `auto:orphans`. The first `+` is the usual syntax for a
reference to a set. Only a reference name can contain a colon. A model name or a
var name cannot contain a colon.

llama-swap makes the orphan list one time, when it reads the configuration, and
sorts the list by model ID. The expression is therefore always the same. For
example, a leaf names `a`, but no leaf names `b` or `c`. Then `+auto:orphans`
operates as `(b | c)`:

```yaml
sets:
  always:  "task-small & embed-model"
  main:    "+always & moe-medium & (dense-a | dense-b)"
  scratch: "+always & +auto:orphans"
```

If there are no orphan models, llama-swap removes the `+auto:orphans` term. An
empty term also moves through references. For example, the set `empty` resolves
only to an empty `+auto:orphans`. The set `outer: "+empty & x"` then operates as
`x`. llama-swap can never select a set that contains only an empty
`+auto:orphans`.

If you define a set with the name `auto:orphans`, llama-swap uses your set and
does not make the automatic set.

If a set refers to `+auto:orphans`, llama-swap writes one of these lines to the
log at startup and at each reload of the configuration:

- `matrix: synthesized set "auto:orphans" = (modelA | modelB | ...)`
- `matrix: synthesized set "auto:orphans" is empty; +auto:orphans terms dropped`
- `matrix: set "auto:orphans" is user-defined; orphan synthesis disabled`

If you change `models:`, llama-swap makes a new orphan list at the next reload.
This is the intended behavior.

## `capacity` — declared resource pools

Any combination that fits every pool's limit may coexist, without listing
combinations. Pool names and units are yours to choose: RAM, individual GPUs,
or other resources. Use the same unit for a pool's limit and its model
requirements, including context and backend overhead. llama-swap does not
measure usage or assign GPUs; configure device placement in each model's `cmd`.

```yaml
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools:
          ram: 20000
          gpu0: 12000
models:
  a:
    cmd: llama-server -m /models/a.gguf --port ${PORT}
    capacities:
      ram: 10000
      gpu0: 6000
    evict_cost: 100
  b:
    cmd: llama-server -m /models/b.gguf --port ${PORT}
    capacities:
      ram: 5000
    evict_cost: 1
  c:
    cmd: llama-server -m /models/c.gguf --port ${PORT}
    capacities:
      ram: 5000
    evict_cost: 1
  d:
    cmd: llama-server -m /models/d.gguf --port ${PORT}
    capacities:
      ram: 10000
      gpu0: 6000
```

A, B and C fit exactly. Requesting D evicts B+C (cost 2), retaining A
(cost 100). A request that already fits causes no eviction. Only the requested
model starts. The planner chooses a complete eviction set by:

1. Prefer plans that keep every model with requests in flight.
2. Choose the lowest summed `evict_cost`, like matrix's `evict_costs`.
3. Evict the fewest models for equal cost.
4. Break remaining ties by lexicographically comparing the sorted evicted model IDs.

`evict_cost` is an optional nonnegative integer, default 0. Higher costs favor
keeping a model resident, even when that requires more evictions elsewhere.
It expresses your workload preference and is not measured from load time.
With equal costs, a required large victim is evicted alone; adding an unneeded
small utility model would lose the eviction-count tie.

`capacities` is optional, defaulting to an empty dictionary. Omitted pools
consume zero; an omitted or empty dictionary declares no resource usage and
does not force other models out. Declare all resources a model actually needs
to avoid exceeding hardware limits. Peer models consume no local capacity.

Pool limits must be positive integers; requirements and eviction costs must be
nonnegative integers within int64. Unknown pool names, requirements exceeding
a pool's limit, fractions, and overflowing sums of requirements or costs are
configuration errors. Other engines' settings may remain under
`routing.router.settings`; `use` selects the active engine. Migrate legacy
top-level `groups`/`matrix` into `routing` before using the new routing block.

Pending starts count against the budget. If idle models cannot free enough
capacity across all pools, the request waits and the planner retries when a
model finishes its remaining requests. TTL and explicit unload release capacity
when the process stops. Preload uses the same router and may evict earlier
preloads. Profiles and selectors resolve to the concrete model before accounting. Local spillover
targets must fit together. Reload builds a fresh router using the new budget,
and the old server shuts down through the existing reload lifecycle.
Accounting is per router instance: reload constructs the new server before
stopping the old one, so new requests or preloads can briefly overlap old
processes. Allow headroom when reloading near the physical memory limit.

Search operates only on resident models, with exponential worst-case work. It
stops after 100,000 search nodes and uses the best feasible plan found, which
may not have the lowest cost or fewest evictions. Eviction logs include
`search_limited=true` when this happens. The fallback still fits every pool,
and models whose eviction is unnecessary are retained.

## Which one?

Use **group** if your setup is describable as "these run together, those swap
out". It is easier to read and easier to get right.

Use **matrix** when the combinations depend on which models are involved — a
70B that needs every GPU alone, versus several small models that fit together,
versus a mid-size LLM plus TTS. Groups cannot express that; matrix can.

Use **capacity** when every combination within the declared resource limits is
valid and maintaining explicit matrix combinations would be tedious.

## Request ordering

Queued requests are FIFO. You can give some models priority:

```yaml
routing:
  scheduler:
    use: fifo
    settings:
      fifo:
        priority:
          interactive-model: 10
          batch-model: 1
```

Higher numbers are serviced first. Models default to 0.

A key can be a model ID or one of its aliases, and an alias sets the
priority of the model it resolves to. List each model once: naming the same
model by its ID and an alias (or by two aliases) stops the config from
loading with `routing.scheduler.settings.fifo.priority lists model "..."
more than once (by ID or alias)`.

## Related

- `reference/config/routing` — the full annotated section
- `guides/model-runtime/ttl-and-unloading` — reclaiming VRAM from idle models
- `guides/routing/profiles-and-selectors` — the `fit` selector, which picks
  whichever target the capacity router can run most cheaply right now
- `guides/tools/kubeswap` — the kubeswap Helm chart, whose
  `config.matrix` builds this section from the model roster
