# Fulcro GPU scheduler: final assessment

## V5 update (2026-12-20), branch `fulcro/integracion` at `1e5b285`

Local branch, not pushed and not deployed. It merges the scheduler, the test
branch and the multi-GPU Model Manager with upstream `main` (`0ac22ea`) and
upstream PRs #1475 and #1496. Where this section and the older text below
disagree, this section is current.

### Added

- **Any existing command is accepted.** The 17 production models (text,
  embeddings, image, video, music) validate after conversion to `placement`.
  This checks configuration only; they have not all been served this way.
- **GPU loss.** Each UUID is ONLINE, SUSPECT or OFFLINE. Two explicit probe
  errors or four timeouts take it offline; three good probes bring it back.
  A model that fails to load three times on a GPU is kept off it for 60 s.
- **`serialLoads`** (FIFO setting, default off): one large load at a time. Two
  simultaneous loads share the NVMe (1.3 GB/s alone, 0.7 GB/s each together).
- **`evictionPolicy: demand`** (default `lru`): keeps the busier model loaded
  for up to 60 s.

### Verified by Claude at `1e5b285`

| Check | Result |
|---|---|
| `make test-all` | exit 0 |
| `go test -race -count=3` (router, process, server, config, modelmanager, hw) | exit 0 |
| Matrix fixture structure (`check_matrix.py`) | 43 cases, 0 contradictions |
| `svelte-check` | exit 0 |
| Vitest | 669/670; `chatImages.test.ts` (upstream) needs `Promise.withResolvers`, missing in the local Node |
| Simulated GPU loss during a load | load stopped in 3.2 s, the other GPU kept serving, the GPU was reused after recovery |

### Simulated mean wait (real binary, stand-in `llama-server`, 15 min sessions, one slot)

| Traffic | `fit` | `serialLoads` + `lru` | `serialLoads` + `demand` |
|---|---|---|---|
| One dominant model | 20.2 s | 15.5 s (prototype, other run) | 12.8 s |
| Dominant model changes every 5 min | 21.2 s | 15.0 s | 14.0 s |
| Agent sessions | 15.5 s | 9.5 s | 10.5 s |

`fit` returned a few 429 responses when one model queued more than 10
requests, the default concurrency limit, which applies to both.

### Two physical P40, through LiteLLM

Production binary with `fit` against `1e5b285` with `serialLoads` + `lru`. Same
requests, alternating order, load time included, short contexts, one slot.

| Mixed traffic, 9 paired runs | `fit` | `serialLoads` + `lru` |
|---|---|---|
| Errors | 0 of 158 | 0 of 158 |
| Mean wait | 26.1 s | 24.3 s |
| p50 | 22.3 s | 23.2 s |
| p95 | 67.6 s | 56.7 s |
| p99 | 103.0 s | 66.3 s |
| Total time | 24 min 45 s | 25 min 19 s |

Mean difference per run: -1.1 s, 95% interval about +/-3.1 s, better in 5 of 9.
**This is a tie.** The long waits look shorter, but nine runs do not prove it.
Agent sessions (4 runs, 59 requests each): 8.6 s against 7.6 s, also a tie;
only two models appeared, so each had its own GPU. One aborted run, stopped by
the watchdog when production loaded a model, was excluded and repeated. The
simulated advantage was not confirmed on hardware.

### Slots on one physical P40 (35B MoE, production flags, 4 agents, 12 tasks)

| Context per agent | `-np 2` | `-np 4` | Correct |
|---|---|---|---|
| 10k tokens | 133 s, 134 s | 62 s, 61 s | 12/12 each |
| 37k tokens (one run) | 655 s | 248 s | 12/12 each |

Same total context, so the limit per agent drops from 196k to 98k tokens. All
runs used `--ctx-checkpoints 1`. Each checkpoint takes about 68 MiB of host RAM;
with the production default the process exceeded a 2.3 GB cap and was killed.

Output fidelity was the same (28 of 32) with one slot, with four slots used in
turn or in parallel, and without MTP, so slots did not change the answers.

Endurance run, `-np 4 --ctx-checkpoints 1`, with a second model on the other
P40: 3 h 10 min of the planned 4 h, cut by the watchdog when production loaded a
model. 1676 requests, no errors, no empty answers, no data from another agent,
contexts up to 93,691 tokens, 97% correct (99-100% from 10k tokens, 85% below).
Process RAM averaged 2459 MB in the first hour and 2526 MB in the third.
Available host RAM fell further, from about 2.2 GB to 1.75 GB on average
(minimum 1.59 GB). These processes do not explain that drop, and its cause was
not identified. No Xid, AER or OOM events.

Sharing one model beats separate copies. With 3 agents on one P40 (two runs,
9/9 correct each): three separate 9B models gave 30 tok/s in total, one shared
9B with 3 slots 60, and the shared 35B with 3 slots 82. The separate copies ran
with smaller batches (256/128), which mainly slows their prompt processing.

### Recommendation

1. Keep two slots for the 35B. Four slots were faster in these tests, but they
   cap each request at 98k tokens, and 15% of real requests (1,811 of 11,875 in
   21 days) are longer. Limited context checkpoints are still worth using.
2. Speed does not justify replacing `fit`: they tie on hardware. The reasons to
   deploy this branch are GPU loss handling, manual GPU control and one entry
   per model. If deployed, use `serialLoads` with `lru`.
   Keep `demand` off: in simulation it only helps when one model dominates
   steadily, and slightly hurts agent traffic.
3. Keep replicas, tensor split and unified KV off. Layer split gave no speed.
   The others did not fit in the available host RAM.

### Open

- Production validation is in progress. With placement enabled and a 3.6 GB
  container cap, 10 of the 17 models have answered through LiteLLM. Two large
  models loaded together with default batch sizes left only 445 MB of host RAM;
  smaller batches (`-b 1024 -ub 512`) raised that to about 2 GB.
- Watch available host RAM: it fell during the endurance run for an unknown reason.
- The cause of the PCIe failure of 2026-12-19 is unknown. Logs show a fatal
  Surprise Down error on the root port 76 s before memory ran out.
- Upstream PR #1442 was left out because it changes the order `fit` uses.

---

# Previous assessment (V4)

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
