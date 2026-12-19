# Fulcro GPU scheduler: final assessment

Date: 2026-12-19. Branch `fulcro/v4-main`, merged with `origin/main` at
`14a4602` on top of `fulcro/v4-implementation` (`9aa5365`).
Implementation: Codex. Design contracts, review and independent verification:
Claude.

**Status: accepted for development and compatible with current `main` at the
merge above. Validated on two physical P40. Not deployed.**

## Delivered

| Block | Commits | Scope |
|---|---|---|
| Placement (V4) | `7c8ffb9` | Per-GPU budgets, atomic reservations, LRU eviction, splits, TTL, claims, retries |
| Elastic replicas | `91a5871`, `7745c15` | Opt-in second copy chosen by ETA, draining, recovery, promotion |
| Manual control | `a414866`, `3982dfd`, `6b30b5d` | Policies, per-request override, moves, queue reassignment, operator API |
| UI | `196be90`, `9901509` | Hardware cards, policy table, queue, Playground destination |
| Coverage | `41224c9` | T02, T12, T18, T22, event fuzzing, stable model manager tests |

Placement is active only with `routing.router.settings.capacity.placement`.
Without it the scheduler keeps its previous code path.

## Verified on the implementation branch before the main merge

| Check | Result |
|---|---|
| `make test-all` (includes `-race`) | exit 0 |
| 43 matrix rows through the real planner | 43/43, 0 contradictions |
| Replica scenarios R01-R18 | pass |
| Manual scenarios M01-M16 | pass |
| Temporal scenarios T01-T24 | covered by named or equivalent scheduler, router, config and UI tests |
| Random event sequences (budget, copies, no stop while serving) | 4000 pass |
| Random sequences without cancellation (every request answered) | 4000 pass |
| `svelte-check`, UI build, Playwright | 0 errors, build ok, 14/14 |
| Vitest | 599/600 on Node 20; `chatImages.test.ts` (unchanged) needs Node 22 |

End to end, the real binary ran with two fake GPU UUIDs and a stand-in
`llama-server`: device selection through `CUDA_VISIBLE_DEVICES`, eviction,
moves, reassignment including 409, queue timeout, replica start by measured
ETA, and draining without interrupting active requests.

T11, T12, T13, T17, T23 and T24 are covered by tests that do not carry the
scenario number in their name.

## Verified on two physical Tesla P40

Measured through a LiteLLM proxy, 78 requests per variant in four identical sequences. Load time is included. Contexts were kept short because the host is low on RAM, so only the comparison matters.

| | One fixed card | `fit` selector | This branch |
|---|---|---|---|
| Errors | 0 | 0 | 0 |
| Mean wait | 52.3 s | 32.3 s | 39.7 s |
| Total time | 15 min 28 s | 12 min 17 s | 14 min 8 s |
| Model loads | 24 | 18 | 25 |

Automatic load, eviction, forced card, split, context change, unknown GPU (400) and streaming during a load also worked on the hardware.
The simulation predicted a tie with `fit`; on the hardware the branch loaded models more often and was slower.

**Recommendation:** use the existing `fit` selector. Do not deploy this branch for speed; what it adds is manual GPU control and one entry per model.

## Pending

- The speed comparison predates the last fixes. The final version passed every functional case on the P40, including model TTL, but its speed was not measured again.
- With placement enabled, commands that set `-ngl` or `-ot`, and servers other than `llama-server`, are rejected. Existing configurations need changes first.
- LiteLLM does not forward the client's `X-Llama-Swap-GPU` header; use aliases with fixed `extra_headers`.
- Replicas showed no gain in an earlier run with little free RAM; they stay off by default.

## Main compatibility validation

The `fulcro/v4-main` merge adds credential-bound `allowHeaderFlag: gpu` and
`allowHeaderFlag: context-tokens` grants, preserves refused-header context so
placement returns 403 before admission, and strips placement controls before
peer forwarding. `make test-dev`, `make test-all`, svelte-check, Vitest,
production UI build, and Playwright all pass on this merged tree. Staticcheck
still reports existing warnings; `make test-dev` treats those as non-fatal.

## Provisional, configurable decisions

- Replicas are off unless `maxReplicas: 2`; without timing samples requests
  wait, unless `replicaQueueThreshold` is set.
- ETA uses a moving average of observed durations and ignores prompt size and
  batching.
- Replicas are evicted before primary instances. Active inference is never
  stopped automatically.
- Runtime policy changes do not survive a restart unless saved in the Model
  Manager.
