<script lang="ts">
  import { onMount } from "svelte";
  import { fetchPerformance } from "../stores/api";
  import { Button } from "$lib/components/ui/button";
  import {
    applyPlacementMove,
    cancelPlacementMove,
    fetchManualPlacement,
    placementRevision,
    placementStatus,
    previewPlacementMove,
    reassignPlacementRequest,
    putPlacementPolicy,
    PlacementAPIError,
  } from "../stores/manualPlacement";
  import type { ManualModelPlacement, ManualPlacementStatus } from "../lib/types";

  interface MoveImpact {
    planAction?: unknown;
    planReason?: unknown;
    planDetail?: unknown;
    activeRequests?: unknown;
    victims?: unknown;
    claimBlocked?: unknown;
  }

  let { view }: { view: "hardware" | "models" } = $props();
  let status = $derived<ManualPlacementStatus | null>($placementStatus);
  let loading = $state(true);
  let error = $state("");
  let unavailable = $state(false);
  let busy = $state("");
  let impacts = $state<Record<string, MoveImpact>>({});
  let impactTargets = $state<Record<string, string[]>>({});
  let requestTargets = $state<Record<string, string>>({});
  let policySelections = $state<Record<string, string>>({});
  let showAllPolicies = $state(false);
  let gpuReadouts = $state<Record<string, { name: string; temperature?: number }>>({});
  let epoch = 0;

  const gib = (value: number | null | undefined) => value == null
    ? "Unknown"
    : `${(value / 1024 ** 3).toFixed(2)} GiB`;
  const shortGPU = (uuid: string) => uuid.length > 14 ? `${uuid.slice(0, 8)}…${uuid.slice(-4)}` : uuid;
  const gpuLabel = (uuid: string) => {
    const index = status?.gpus.findIndex((gpu) => gpu.uuid === uuid) ?? -1;
    return index < 0 ? shortGPU(uuid) : `GPU ${index} · ${shortGPU(uuid)}`;
  };
  const instanceState = (instance: { draining: boolean; state: string; active: number }) =>
    instance.draining ? "DRAINING" : instance.state === "loading" ? "LOADING" : instance.active > 0 ? "ACTIVE" : instance.state.toUpperCase();
  let activeRequests = $derived(status?.requests.filter((request) => request.state === "active" || request.state === "pending") ?? []);
  let visiblePolicies = $derived((status?.models ?? []).filter((model) => showAllPolicies || status?.instances.some((instance) => instance.model === model.model)));
  const requestExplanation = (reason: string | undefined) => {
    reason ??= "";
    const value = reason.toLowerCase();
    if (value.includes("capacity") || value.includes("gpu")) return "Waiting for enough GPU memory to become available.";
    if (value.includes("load") || value.includes("starting")) return "Waiting for the selected model to finish loading.";
    if (value.includes("drain") || value.includes("request")) return "Waiting for active requests on a model being moved to finish.";
    return reason || "Waiting for a GPU placement decision.";
  };

  async function load() {
    const request = ++epoch;
    loading = status === null;
    try {
      const next = await fetchManualPlacement();
      if (request !== epoch) return;
      unavailable = next === null;
      policySelections = Object.fromEntries((next?.models ?? []).map((model) => [model.model, policyValue(model)]));
      for (const [model, target] of Object.entries(impactTargets)) {
        const current = next?.models.find((entry) => entry.model === model);
        if (!current || current.mode === "auto" || current.gpus.join(",") !== target.join(",")) {
          delete impacts[model];
          delete impactTargets[model];
        }
      }
      impacts = impacts;
      impactTargets = impactTargets;
      error = "";
    } catch (cause) {
      if (request !== epoch) return;
      const statusCode = cause instanceof PlacementAPIError ? cause.status : 0;
      unavailable = false;
      error = statusCode === 403
        ? "403: manual GPU controls require operator access. GPU overrides also require a credential with allowHeaderFlag: gpu."
        : cause instanceof Error ? cause.message : "Unable to read placement status.";
    } finally {
      if (request === epoch) loading = false;
    }
  }

  async function refreshAfterError(cause: unknown, fallback: string) {
    const message = cause instanceof Error ? cause.message : fallback;
    await load();
    error = message;
  }

  onMount(() => {
    let active = true;
    let firstRevision = true;
    const unsubscribe = placementRevision.subscribe(() => {
      if (firstRevision) { firstRevision = false; return; }
      if (active) void load();
    });
    void load();
    let perfActive = true;
    const loadPerf = async () => {
      const perf = await fetchPerformance();
      if (!perfActive || !perf?.enabled) return;
      const next: Record<string, { name: string; temperature?: number }> = {};
      for (const device of perf.devices.filter((item) => item.kind === "gpu")) {
        const series = perf.series.find((item) => item.device === device.id && item.metric === "gpu.temp");
        next[device.uuid ?? device.id] = { name: device.name, temperature: series?.v.length ? series.v[series.v.length - 1] : undefined };
      }
      gpuReadouts = next;
    };
    if (view === "models") void loadPerf();
    const perfTimer = view === "models" ? setInterval(() => { if (document.visibilityState === "visible") void loadPerf(); }, 5000) : undefined;
    const timer = setInterval(() => { if (document.visibilityState === "visible") void load(); }, 5000);
    return () => { active = false; perfActive = false; unsubscribe(); clearInterval(timer); if (perfTimer) clearInterval(perfTimer); epoch++; };
  });

  function policyValue(policy: ManualModelPlacement): string {
    if (policy.mode === "auto") return "auto";
    return `${policy.mode}|${policy.gpus.join(",")}`;
  }

  async function changePolicy(model: ManualModelPlacement, value: string) {
    const [mode, raw = ""] = value.split("|");
    delete impacts[model.model];
    delete impactTargets[model.model];
    impacts = impacts;
    impactTargets = impactTargets;
    policySelections = { ...policySelections, [model.model]: value };
    busy = `policy:${model.model}`;
    error = "";
    try {
      await putPlacementPolicy(model.model, mode, raw ? raw.split(",") : []);
      await load();
    } catch (cause) {
      await refreshAfterError(cause, "Could not update model policy.");
    } finally {
      busy = "";
    }
  }

  async function previewMove(model: ManualModelPlacement) {
    if (model.mode === "auto" || model.gpus.length === 0) return;
    busy = `preview:${model.model}`;
    error = "";
    try {
      const target = [...model.gpus];
      const impact = await previewPlacementMove(model.model, target) as MoveImpact;
      impacts = { ...impacts, [model.model]: impact };
      impactTargets = { ...impactTargets, [model.model]: target };
    } catch (cause) {
      await refreshAfterError(cause, "Could not preview the move.");
    } finally {
      busy = "";
    }
  }

  async function confirmMove(model: ManualModelPlacement) {
    const target = impactTargets[model.model];
    if (!target || !impacts[model.model] || impacts[model.model].claimBlocked || impacts[model.model].planAction === "reject") return;
    busy = `move:${model.model}`;
    error = "";
    try {
      await applyPlacementMove(model.model, target);
      delete impacts[model.model];
      delete impactTargets[model.model];
      impactTargets = impactTargets;
      await load();
    } catch (cause) {
      await refreshAfterError(cause, "Could not start the move.");
    } finally {
      busy = "";
    }
  }

  async function cancelMove(model: string) {
    busy = `cancel:${model}`;
    error = "";
    try {
      await cancelPlacementMove(model);
      await load();
    } catch (cause) {
      await refreshAfterError(cause, "Could not cancel the move.");
    } finally {
      busy = "";
    }
  }

  function requestOptions(model: string): { value: string; label: string }[] {
    const config = status?.models.find((entry) => entry.model === model);
    if (!config) return [{ value: "", label: "Use model policy" }];
    const options = [{ value: "", label: "Use model policy" }, { value: "auto", label: "Auto" }];
    for (const gpu of status?.gpus ?? []) {
      options.push({ value: `prefer|${gpu.uuid}`, label: `Prefer ${gpuLabel(gpu.uuid)}` });
      options.push({ value: `force|${gpu.uuid}`, label: `Force ${gpuLabel(gpu.uuid)}` });
    }
    if (config.splitGPUs.length > 1) {
      options.push({ value: `split|${config.splitGPUs.join(",")}`, label: `Split · ${config.splitGPUs.map(gpuLabel).join(" + ")}` });
    }
    for (const instance of status?.instances.filter((entry) => entry.model === model && !entry.draining) ?? []) {
      options.push({ value: `instance|${instance.id}`, label: `Instance ${instance.id} · ${instance.gpus.map(gpuLabel).join(", ")}` });
    }
    return options;
  }

  async function reassign(request: ManualPlacementStatus["requests"][number]) {
    const choice = requestTargets[request.id] ?? "";
    const [mode, raw = ""] = choice.split("|");
    busy = `request:${request.id}`;
    error = "";
    try {
      await reassignPlacementRequest(request.id, request.revision, request.model, mode, raw ? raw.split(",") : []);
      await load();
    } catch (cause) {
      await refreshAfterError(cause, "Could not update request destination.");
    } finally {
      busy = "";
    }
  }

  const moveBlocked = (impact?: MoveImpact) => !impact || Boolean(impact.claimBlocked) || impact.planAction === "reject";
  function cancelPreview(model: string) {
    delete impacts[model];
    delete impactTargets[model];
    impacts = impacts;
    impactTargets = impactTargets;
  }
</script>

{#if !unavailable}
  {#if error}
    <div class="mb-3 rounded-md border border-destructive/50 bg-destructive/5 p-3 text-sm" role="alert">
      <div class="flex flex-wrap items-center justify-between gap-2"><span>{error}</span><Button variant="outline" size="sm" onclick={() => load()}>Refresh</Button></div>
    </div>
  {/if}
  {#if loading && !status}
    <div class="rounded-lg border p-4 text-sm text-muted-foreground" aria-live="polite">Loading GPU placement…</div>
  {:else if status}
    {#if view === "hardware"}
      <section class="mb-4 space-y-3" aria-labelledby="placement-hardware-title">
        <div><h3 id="placement-hardware-title" class="text-lg font-semibold">GPU placement</h3><p class="text-sm text-muted-foreground">Scheduler VRAM accounting and processing load are separate measurements.</p></div>
        {#if status.gpus.length === 0}
          <div class="rounded-lg border p-4 text-sm text-muted-foreground">No GPU devices reported.</div>
        {:else}
          <div class="grid gap-3 sm:grid-cols-2 2xl:grid-cols-3">
            {#each status.gpus as gpu (gpu.uuid)}
              {@const residents = status.instances.filter((instance) => instance.gpus.includes(gpu.uuid))}
              <article class="min-w-0 rounded-lg border p-4">
                <h4 class="truncate font-medium" title={gpu.uuid}>{gpuLabel(gpu.uuid)}</h4>
                <dl class="mt-3 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1.5 text-sm">
                  <dt class="text-muted-foreground">VRAM capacity</dt><dd>{gib(gpu.capacityBytes)}</dd>
                  <dt class="text-muted-foreground">Used</dt><dd>{gib(gpu.usedBytes)}</dd>
                  <dt class="text-muted-foreground">Reserved</dt><dd>{gib(gpu.reservedBytes)}</dd>
                  <dt class="text-muted-foreground">Effective free</dt><dd>{gib(gpu.effectiveBytes)}</dd>
                  <dt class="text-muted-foreground">External VRAM</dt><dd>{gib(gpu.externalBytes)} · {gpu.memoryFresh ? "fresh" : "unavailable"}</dd>
                  <dt class="text-muted-foreground">Processing load</dt>
                  <dd>{gpu.loadPercent == null ? "Unknown" : `${gpu.loadPercent.toFixed(1)}% · ${gpu.fresh ? "fresh" : "stale"}`}</dd>
                </dl>
                {#if gpu.unavailableReason}<p role="status" class="mt-2 text-sm text-destructive">GPU unavailable: {gpu.unavailableReason}. New loads are blocked.</p>{/if}
                <h5 class="mt-4 text-xs font-semibold uppercase tracking-wide text-muted-foreground">Resident instances</h5>
                {#if residents.length === 0}<p class="mt-1 text-sm text-muted-foreground">None</p>{:else}
                  <ul class="mt-1 space-y-1 text-sm">
                    {#each residents as instance (`${instance.model}:${instance.id}`)}
                      <li class="break-words"><span class="font-medium">{instance.model}</span> · {instance.role} · {instanceState(instance)} · {instance.active}/{instance.slots} active</li>
                    {/each}
                  </ul>
                {/if}
              </article>
            {/each}
          </div>
        {/if}
      </section>
    {:else}
      <section class="space-y-4" aria-labelledby="placement-controls-title">
        <div><h3 id="placement-controls-title" class="text-lg font-semibold">Manual GPU placement</h3><p class="text-sm text-muted-foreground">Policy changes take effect at runtime. To keep them after restart, save the placement defaults in Model Manager. Desired policy is separate from the GPUs currently serving each model.</p></div>

        {#if view === "models" && status.gpus.length}
          <section aria-label="GPU model status" class="grid gap-2 sm:grid-cols-2">
            {#each status.gpus as gpu, index (gpu.uuid)}
              {@const residents = status.instances.filter((instance) => instance.gpus.includes(gpu.uuid))}
              {@const readout = gpuReadouts[gpu.uuid]}
              <article class="rounded-lg border p-3 text-sm">
                <h4 class="font-semibold" title={gpu.uuid}>GPU {index}{#if readout} · {readout.name}{#if readout.temperature !== undefined} · {readout.temperature.toFixed(0)} °C{/if}{/if}</h4>
                <p class="text-muted-foreground">{gpu.usedBytes != null ? gib(gpu.usedBytes) : "Usage unavailable"} used{gpu.capacityBytes != null ? ` of ${gib(gpu.capacityBytes)}` : ""}</p>
                {#if residents.length}
                  <ul class="mt-1 space-y-1">{#each residents as instance (`${instance.model}:${instance.id}`)}<li class="break-all">{instance.model} · {instance.active > 0 ? "working" : instance.state === "loading" ? "loading" : "idle"} · {instance.active} active</li>{/each}</ul>
                {:else}<p class="text-muted-foreground">No model resident</p>{/if}
              </article>
            {/each}
          </section>
          {#if activeRequests.some((request) => request.state === "pending")}
            <section aria-label="GPU request queue" class="rounded-lg border p-3 text-sm">
              <h4 class="font-semibold">Waiting requests</h4>
              <ul class="mt-1 space-y-1">{#each activeRequests.filter((request) => request.state === "pending") as request (request.id)}<li><span class="font-medium">{request.model}</span>: {requestExplanation(request.reason)}</li>{/each}</ul>
            </section>
          {/if}
        {/if}

        <details open class="rounded-lg border">
          <summary class="cursor-pointer px-4 py-3 font-semibold">Model policies ({status.models.length})</summary>
          {#if view === "models" && status.models.some((model) => !status?.instances.some((instance) => instance.model === model.model))}
            <label class="mx-4 mb-2 flex items-center gap-2 text-sm"><input type="checkbox" bind:checked={showAllPolicies} />Show models without a resident instance</label>
          {/if}
          {#if status.models.length === 0}
            <p class="px-4 pb-4 text-sm text-muted-foreground">No configured local models are available for placement control.</p>
          {:else}
            <div role="table" aria-label="Model placement policies" class="divide-y">
              <div role="row" class="hidden grid-cols-[minmax(8rem,1fr)_minmax(12rem,1.3fr)_minmax(12rem,1.3fr)_auto] gap-3 bg-muted/40 px-4 py-2 text-xs font-medium text-muted-foreground sm:grid">
                <div role="columnheader">Model</div><div role="columnheader">Desired policy</div><div role="columnheader">Effective placement</div><div role="columnheader">Move</div>
              </div>
              {#each visiblePolicies as model (model.model)}
                {@const live = status.instances.filter((instance) => instance.model === model.model)}
                {@const impact = impacts[model.model]}
                <div role="row" class="grid gap-3 px-4 py-3 sm:grid-cols-[minmax(8rem,1fr)_minmax(12rem,1.3fr)_minmax(12rem,1.3fr)_auto] sm:items-center">
                  <div role="cell" class="min-w-0"><span class="mb-1 block text-xs text-muted-foreground sm:hidden">Model</span><span class="break-all font-medium">{model.model}</span></div>
                  <div role="cell" class="min-w-0">
                    <label class="grid gap-1 text-sm"><span class="text-xs text-muted-foreground sm:hidden">Desired policy</span>
                      <select class="h-9 w-full rounded-md border bg-background px-2" aria-label={`Desired policy for ${model.model}`} value={policySelections[model.model] ?? policyValue(model)} disabled={busy !== ""} onchange={(event) => changePolicy(model, event.currentTarget.value)}>
                        <option value="auto">Auto</option>
                        {#each status.gpus as gpu, index (gpu.uuid)}
                          <option value={`prefer|${gpu.uuid}`} title={gpu.uuid}>Prefer GPU {index} · {shortGPU(gpu.uuid)}</option>
                          <option value={`force|${gpu.uuid}`} title={gpu.uuid}>Force GPU {index} · {shortGPU(gpu.uuid)}</option>
                        {/each}
                        {#if model.splitGPUs.length > 1}<option value={`split|${model.splitGPUs.join(",")}`} title={model.splitGPUs.join(", ")}>Split · {model.splitGPUs.map(gpuLabel).join(" + ")}</option>{/if}
                      </select>
                    </label>
                  </div>
                  <div role="cell" class="min-w-0 text-sm"><span class="mb-1 block text-xs text-muted-foreground sm:hidden">Effective placement</span>
                    {#if live.length}{#each live as instance, i (`${instance.model}:${instance.id}`)}{#if i}<br />{/if}<span title={instance.gpus.join(", ")}>{instance.id} · {instance.gpus.map(gpuLabel).join(", ")}</span> · {instanceState(instance)}{/each}{:else}<span class="text-muted-foreground">No resident instance</span>{/if}
                  </div>
                  <div role="cell" class="flex flex-wrap items-center gap-2"><span class="w-full text-xs text-muted-foreground sm:hidden">Move</span>
                    {#if model.mode !== "auto" && model.gpus.length}<Button variant="outline" size="sm" disabled={busy !== ""} onclick={() => previewMove(model)}>Preview move</Button>{:else}<span class="text-xs text-muted-foreground">Auto placement</span>{/if}
                  </div>
                  {#if impact}
                    <div class="rounded-md bg-muted/50 p-3 text-sm sm:col-span-4" aria-live="polite">
                      <p>Preview target: {impactTargets[model.model]?.map(gpuLabel).join(", ") || "Unknown"}</p>
                      <p>Plan: {String(impact.planAction ?? "unknown")} · {String(impact.planReason ?? "")}</p>
                      <p>Active requests: {String(impact.activeRequests ?? "unknown")} · victims: {Array.isArray(impact.victims) ? impact.victims.join(", ") || "none" : "unknown"}</p>
                      {#if impact.planDetail}<p class="mt-1 text-muted-foreground">{String(impact.planDetail)}</p>{/if}
                      {#if impact.claimBlocked}<p class="mt-1 text-destructive">A queued request has reserved this capacity.</p>{/if}
                      <div class="mt-2 flex flex-wrap gap-2">
                        <Button size="sm" disabled={busy !== "" || moveBlocked(impact)} onclick={() => confirmMove(model)}>Confirm move</Button>
                        <Button size="sm" variant="ghost" disabled={busy !== ""} onclick={() => cancelPreview(model.model)}>Cancel preview</Button>
                      </div>
                    </div>
                  {/if}
                </div>
              {/each}
            </div>
          {/if}
        </details>

        {#if status.moves.length || activeRequests.length}
        {#if status.moves.length}
          <section aria-labelledby="pending-moves-title" class="rounded-lg border p-4">
            <h4 id="pending-moves-title" class="font-semibold">Pending moves</h4>
            <ul class="mt-2 space-y-2">
              {#each status.moves as move (move.model)}
                <li class="flex flex-wrap items-center justify-between gap-2 text-sm"><span title={move.gpus.join(", ")}>{move.model} · {move.state} · {move.gpus.map(gpuLabel).join(", ")}</span><Button size="sm" variant="outline" disabled={busy !== ""} onclick={() => cancelMove(move.model)}>Cancel move</Button></li>
              {/each}
            </ul>
          </section>
        {/if}

        {#if activeRequests.length}<section class="rounded-lg border p-4" aria-labelledby="placement-queue-title">
          <h4 id="placement-queue-title" class="font-semibold">Active and pending requests</h4>
          {#if activeRequests.length > 0}
            <div class="mt-3 overflow-x-auto">
              <table class="w-full min-w-[760px] text-left text-sm">
                <thead class="border-b text-xs text-muted-foreground"><tr><th class="p-2">Model / ID</th><th class="p-2">Client</th><th class="p-2">Instance / GPU</th><th class="p-2">State / reason</th><th class="p-2">Destination</th><th class="p-2"></th></tr></thead>
                <tbody class="divide-y">
                  {#each activeRequests as request (request.id)}
                    {@const instance = status.instances.find((entry) => entry.id === request.destination)}
                    <tr>
                      <td class="max-w-56 p-2"><div class="break-all font-medium">{request.model}</div><div class="text-xs text-muted-foreground">{request.id} · r{request.revision}</div></td>
                      <td class="max-w-48 break-all p-2">{request.client || "Unknown"}</td>
                      <td class="max-w-56 break-all p-2">{instance ? `${instance.id} · ${instance.gpus.map(gpuLabel).join(", ")}` : request.destination || "Unknown"}</td>
                      <td class="max-w-56 p-2">{request.state}<div class="text-xs text-muted-foreground">{request.reason || "—"}</div></td>
                      <td class="p-2">
                        {#if request.state === "pending"}
                          <select class="h-8 max-w-56 rounded-md border bg-background px-2" aria-label={`New destination for ${request.id}`} value={requestTargets[request.id] ?? ""} disabled={busy !== ""} onchange={(event) => requestTargets = { ...requestTargets, [request.id]: event.currentTarget.value }}>
                            {#each requestOptions(request.model) as option (option.value)}<option value={option.value} title={option.value}>{option.label}</option>{/each}
                          </select>
                        {:else}Read only{/if}
                      </td>
                      <td class="p-2">{#if request.state === "pending"}<Button size="sm" variant="outline" disabled={busy !== ""} onclick={() => reassign(request)}>Apply</Button>{/if}</td>
                    </tr>
                  {/each}
                </tbody>
              </table>
            </div>
          {/if}
        </section>{/if}
        {/if}
      </section>
    {/if}
  {/if}
{/if}
