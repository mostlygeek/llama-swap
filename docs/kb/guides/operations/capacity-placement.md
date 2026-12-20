---
title: GPU capacity placement and elastic replicas
summary: Place models within per-GPU memory budgets and configure measured, opportunistic replicas with graceful recovery.
category: guides
tags: [gpu, capacity, placement, replicas, vram, scheduling]
config_keys: [routing.router.settings.capacity.placement, globalTTL, unloadTimeout, models.*.ttl, models.*.unloadTimeout, models.*.placement.maxReplicas, models.*.placement.replicaMinSavingsSeconds, models.*.placement.replicaQueueThreshold, models.*.placement.replicaTTLSeconds]
updated: 2026-12-19
---

# GPU capacity placement and elastic replicas

Capacity placement accounts for each model's full per-GPU memory vector before
starting a process. `maxReplicas: 0` or `1` preserves single-instance behavior;
`2` opts a model into one opportunistic single-GPU copy on another empty GPU.
Replicas do not use tensor splitting and do not evict other models to start.

The scheduler reuses any READY primary slot first. When every primary slot is
busy, it compares observed load and service durations: estimated primary queue
ETA versus replica load plus service ETA. It starts the copy only when the
estimated saving is greater than `replicaMinSavingsSeconds`. It gathers these
durations from completed scheduler loads and requests. Until both samples are
available, it waits by default. `replicaQueueThreshold` enables an explicitly
experimental queue length fallback; zero disables that fallback.
Service durations are measured per completed inference request. The model's
`ttl` controls idle unloading for both primary and replica instances unless a
positive `replicaTTLSeconds` overrides the replica. An omitted model `ttl`
inherits `globalTTL`; `unloadTimeout` sets the graceful stop limit and defaults
to the global `unloadTimeout`.

The second GPU must have enough effective capacity and contain no other model,
reservation, claim, or queued demand for another model. A replica already
serving requests can enter DRAINING when a feasible request for another model
needs its memory. New requests use the primary or queue; active requests finish
before the process is stopped and its exit is confirmed. An impossible request
does not drain a replica, and protected models remain protected.

`replicaTTLSeconds` optionally overrides the model's idle TTL for the secondary
copy. If unset or zero, the replica inherits the model TTL. TTL unloads never
stop an active inference. A failed replica load is settled once. Callers return
to the primary queue only after the failed replica's stop is confirmed and the
request remains eligible for retry. If process exit is unconfirmed, its memory
remains accounted and callers receive an error instead of returning to the
queue. If the primary disappears, a compatible ready copy serves as an ordinary
model instance: it remains eligible for normal LRU
eviction (unless the model is protected) and uses the model TTL by default.

Example:

```yaml
models:
  large:
    placement:
      singleMiB: 18000
      maxReplicas: 2
      replicaMinSavingsSeconds: 2
      replicaQueueThreshold: 0
      replicaTTLSeconds: 300
```

The ETA settings are admission policy, not measured performance guarantees.
Use production timing telemetry to choose the savings margin; no fixed GPU
throughput assumptions are built into the scheduler.

## Manual routing controls

Capacity placement can store a per-model `placement.policy` with mode `auto`,
`prefer`, `force`, or `split` and stable GPU UUIDs. Runtime operator controls,
request overrides, queue reassignment and safe move confirmation are documented
in [the placement API contract](../../../development/placement-api.md). Changing
a policy does not move a resident; use the separate preview and confirmed move
action when a running model must be reloaded onto the selected devices.
