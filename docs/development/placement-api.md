# Manual placement API (M1)

All endpoints below exist only when `routing.router.use: capacity` and
`routing.router.settings.capacity.placement` are configured. They use the
existing `operator` access grant. The API returns no prompt text or credentials.
GPU selectors are stable configured UUIDs, never CUDA indices.

## State

`GET /api/placement` returns:

- `models`: each configured model's current desired `mode` and GPU UUID set,
  plus `splitGPUs` when its memory vector supports a split policy.
- `gpus`: UUID, configured capacity, scheduler used bytes, claim/reservation
  bytes, effective remaining bytes, optional utilization (`null` when unknown),
  and whether the utilization sample is fresh.
- `instances`: model, physical instance ID, role (`primary`, `replica`, or
  `split`), state, active count, concurrency slots, GPU UUIDs and DRAINING.
- `requests`: stable request ID, revision, model, optional User-Agent client,
  state, predicted/actual destination and decision reason.
- `moves`: operator initiated reloads and their requested GPU sets, with state
  `pending`, `draining` or `loading`.

This is a read-only snapshot and does not reserve capacity.

## Model policy

`PUT /api/placement/policy` accepts one JSON object:

```json
{"model":"models/example","mode":"prefer","gpus":["GPU-11111111-1111-1111-1111-111111111111"]}
```

Modes are `auto` (no GPUs), `prefer` (one UUID, soft preference), `force` (one
UUID, strict), and `split` (two or more UUIDs matching the model's configured
`splitMiB` vector). Updating the live policy does not move a resident. A
successful response returns `model` and `policy`, with `mode` and `gpus` inside
`policy`. To persist the policy in configuration, make the server idle, save
the model manager editor's `placement.policy.mode` and `placement.policy.gpus`
fields, and wait for the configuration reload. The editor applies the saved
policy to the current scheduler; no follow-up PUT is needed.

## Preview and move

`POST /api/placement/move/preview` accepts `{"model":"...","gpus":[...]}`.
It returns `model`, sorted `currentGPUs` and `targetGPUs`, `requiresReload`,
`activeRequests`, planner `planAction`, `planReason` and `planDetail`, eligible
`victims`, and `claimBlocked`. Preview has no side effects. A move already in
progress is reported in `moves`; a conflicting target is rejected.

`POST /api/placement/move` accepts the same object plus `"confirm":true`.
Without confirmation it returns 409. Confirmed movement marks current copies
DRAINING, lets assigned inference finish, confirms process exit and starts a
replacement on the requested device set. New requests wait during the move.
A foreign queued capacity claim blocks movement. One UUID means a single-GPU
instance; two or more require a compatible configured split vector.

`DELETE /api/placement/move` accepts `{"model":"..."}` and cancels a pending
move. It clears DRAINING on source instances that are still present and stops
an operator started replacement load when that load has no inference waiters.
The endpoint returns 204 when cancellation succeeds and 404 when no move exists.
Moves retry on placement capacity events and a bounded scheduler timer. A
blocked destination leaves source instances running; an impossible plan is
rejected before the move is recorded.

## Reassign a queued request

`POST /api/placement/requests/{id}` accepts:

```json
{"revision":1,"model":"models/example","mode":"force","gpus":["GPU-..."]}
```

`model` is required and must equal the request's original model. `mode` and
`gpus` may both be omitted to use the model's current policy. When supplied,
`auto` takes no GPU UUIDs, `prefer` and `force` take exactly one, and `split`
takes at least two and requires a configured split vector. The scheduler checks
the revision and changes the request in one event-loop turn. Its deadline and
response stream are retained. Queue arrival order is retained among requests
of equal priority; a waiter detached from a shared load is reinserted using the
normal priority order without cancelling the other waiters. A request
already handed to a process returns 409. A stale revision also returns 409;
trying to change models returns 400.

## Per-request inference override

Send `X-Llama-Swap-GPU` on a local inference request. Supported values:

- `auto`
- `prefer:<GPU-UUID>`
- `force:<GPU-UUID>`
- `split:<GPU-UUID>,<GPU-UUID>[,...]`
- `instance:<physical-instance-id>` (a compatible primary or replica)

The header requires a real credential and `allowHeaderFlag: gpu`. Context
overrides use the separate `X-Llama-Swap-Context-Tokens` header and require
`allowHeaderFlag: context-tokens`; neither grant authorizes the other header.
The credential must hold an `allowHeaderFlag` grant whose pattern matches the
header flag; a pattern such as `*` also matches. Refused headers are stripped
by auth middleware and return 403 in placement mode,
rather than silently falling back to automatic placement. A single empty
context-token value means no override. A nonempty context override must be a
positive decimal integer and the model must set a positive
`placement.maxContextTokens`; values above that limit are rejected. Both
control headers are removed before any local upstream or peer call. Authorized
malformed or duplicate values return 400. The override applies only to this
request and does not change model policy. `auto` and `prefer` do not move a
resident. An unavailable strict
`force` or `split` destination may move an incompatible idle copy after the
scheduler proves the destination plan is viable; active requests drain first.
If the current replica policy admits a compatible replica at the destination,
it is loaded before relocating a source copy. A request without a context
header uses the model's configured context and reloads a copy left at a
different override. Strict targets never fall back. A draining,
incompatible or split instance cannot be selected as an individual GPU. The
scheduler still enforces active inference protection, VRAM budgets, model
compatibility and older claims. Overrides never duplicate a model when elastic
replicas are disabled.

When placement is enabled, local inference responses include
`X-Llama-Swap-Instance` with the physical instance ID that served the request.
The UI resolves its GPU UUIDs from the current `GET /api/placement` snapshot.

## Status codes and events

- 200: read or policy update accepted.
- 202: confirmed move accepted; inspect `GET /api/placement` for completion.
- 204: pending move cancelled.
- 400: malformed body, policy or GPU set.
- 403: missing grant or unauthorized inference override.
- 404: manual placement disabled or model/request unknown.
- 409: stale/already-dispatched request, missing move confirmation, or a
  conflicting capacity claim/move.
- 503: placement inventory or run loop unavailable.

The existing `GET /api/events` SSE stream publishes `placementChanged` after
operator policy, move and reassignment actions. Clients should fetch the state
endpoint after that event.
