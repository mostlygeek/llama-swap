<script lang="ts">
  import { onMount } from "svelte";
  import { Button } from "$lib/components/ui/button";
  import {
    applyPlacementMove,
    cancelPlacementMove,
    fetchManualPlacement,
    placementRevision,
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
  let status = $state<ManualPlacementStatus | null>(null);
  let loading = $state(true);
  let error = $state("");
  let unavailable = $state(false);
  let busy = $state("");
  let impacts = $state<Record<string, MoveImpact>>({});
  let requestTargets = $state<Record<string, string>>({});
  let epoch = 0;

  const gib = (value: number | null | undefined) => value == null
    ? "Unknown"
    : `${(value / 1024 ** 3).toFixed(2)} GiB`;
  const shortGPU = (uuid: string) => uuid.length > 14 ? `${uuid.slice(0, 10)}…${uuid.slice(-4)}` : uuid;
  const instanceState = (instance: { draining: boolean; state: string; active: number }) =>
    instance.draining ? "DRAINING" : instance.state === "loading" ? "LOADING" : instance.active > 0 ? "ACTIVE" : instance.state.toUpperCase();
  let activeRequests = $derived(status?.requests.filter((request) => request.state === "active" || request.state === "pending") ?? []);

  async function load() {
    const request = ++epoch;
    loading = status === null;
    try {
      const next = await fetchManualPlacement();
      if (request !== epoch) return;
      status = next;
      unavailable = next === null;
      error = "";
    } catch (cause) {
      if (request !== epoch) return;
      const statusCode = cause instanceof PlacementAPIError ? cause.status : 0;
      unavailable = false;
      error = statusCode === 403
        ? "403: manual GPU controls require operator access. Playground overrides also require the root grant."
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
    const timer = setInterval(() => { if (document.visibilityState === "visible") void load(); }, 5000);
    return () => { active = false; unsubscribe(); clearInterval(timer); epoch++; };
  });

  function policyValue(policy: ManualModelPlacement): string {
    if (policy.mode === "auto") return "auto";
    return `${policy.mode}|${policy.gpus.join(",")}`;
  }

  async function changePolicy(model: ManualModelPlacement, value: string) {
    const [mode, raw = ""] = value.split("|");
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
      impacts = { ...impacts, [model.model]: await previewPlacementMove(model.model, model.gpus) as MoveImpact };
    } catch (cause) {
      await refreshAfterError(cause, "Could not preview the move.");
    } finally {
      busy = "";
    }
  }

  async function confirmMove(model: ManualModelPlacement) {
    if (!impacts[model.model] || impacts[model.model].claimBlocked || impacts[model.model].planAction === "reject") return;
    busy = `move:${model.model}`;
    error = "";
    try {
      await applyPlacementMove(model.model, model.gpus);
      delete impacts[model.model];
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
    if (!config) return [{ value: "auto", label: "Use model policy" }];
    const options = [{ value: "", label: "Use model policy" }, { value: "auto", label: "Auto" }];
    for (const gpu of status?.gpus ?? []) {
      options.push({ value: `prefer|${gpu.uuid}`, label: `Prefer ${shortGPU(gpu.uuid)}` });
      options.push({ value: `force|${gpu.uuid}`, label: `Force ${shortGPU(gpu.uuid)}` });
    }
    if (config.splitGPUs.length > 1) {
      options.push({ value: `split|${config.splitGPUs.join(",")}`, label: `Split · ${config.splitGPUs.map(shortGPU).join(" + ")}` });
    }
    for (const instance of status?.instances.filter((entry) => entry.model === model && !entry.draining) ?? []) {
      options.push({ value: `instance|${instance.id}`, label: `Instance ${instance.id} · ${instance.gpus.map(shortGPU).join(", ")}` });
    }
    return options;
  }

  async function reassign(request: ManualPlacementStatus["requests"][number]) {
    const choice = requestTargets[request.id] ?? "auto";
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
                <h4 class="truncate font-medium" title={gpu.uuid}>{shortGPU(gpu.uuid)}</h4>
                <dl class="mt-3 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1.5 text-sm">
                  <dt class="text-muted-foreground">VRAM capacity</dt><dd>{gib(gpu.capacityBytes)}</dd>
                  <dt class="text-muted-foreground">Used</dt><dd>{gib(gpu.usedBytes)}</dd>
                  <dt class="text-muted-foreground">Reserved</dt><dd>{gib(gpu.reservedBytes)}</dd>
                  <dt class="text-muted-foreground">Effective free</dt><dd>{gib(gpu.effectiveBytes)}</dd>
                  <dt class="text-muted-foreground">Processing load</dt>
                  <dd>{gpu.loadPercent == null ? "Unknown" : `${gpu.loadPercent.toFixed(1)}% · ${gpu.fresh ? "fresh" : "stale"}`}</dd>
                </dl>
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
        <div><h3 id="placement-controls-title" class="text-lg font-semibold">Manual GPU placement</h3><p class="text-sm text-muted-foreground">Desired policy is separate from the GPUs currently serving each model.</p></div>

        <div class="grid gap-3 xl:grid-cols-2">
          {#each status.models as model (model.model)}
            {@const live = status.instances.filter((instance) => instance.model === model.model)}
            {@const impact = impacts[model.model]}
            <article class="min-w-0 rounded-lg border p-4">
              <h4 class="break-all font-medium">{model.model}</h4>
              <label class="mt-3 grid gap-1 text-sm">Desired policy
                <select class="h-9 w-full rounded-md border bg-background px-2" aria-label={`Desired policy for ${model.model}`} value={policyValue(model)} disabled={busy !== ""} onchange={(event) => changePolicy(model, event.currentTarget.value)}>
                  <option value="auto">Auto</option>
                  {#each status.gpus as gpu (gpu.uuid)}
                    <option value={`prefer|${gpu.uuid}`}>Prefer {shortGPU(gpu.uuid)}</option>
                    <option value={`force|${gpu.uuid}`}>Force {shortGPU(gpu.uuid)}</option>
                  {/each}
                  {#if model.splitGPUs.length > 1}<option value={`split|${model.splitGPUs.join(",")}`}>Split · {model.splitGPUs.map(shortGPU).join(" + ")}</option>{/if}
                </select>
              </label>
              <p class="mt-2 text-sm"><span class="text-muted-foreground">Effective:</span> {#if live.length}{#each live as instance, i (`${instance.model}:${instance.id}`)}{#if i}, {/if}{instance.id} · {instance.gpus.map(shortGPU).join(", ")} · {instanceState(instance)}{/each}{:else}No resident instance{/if}</p>
              {#if model.mode !== "auto" && model.gpus.length}
                <Button class="mt-3" variant="outline" size="sm" disabled={busy !== ""} onclick={() => previewMove(model)}>Preview and move</Button>
              {/if}
              {#if impact}
                <div class="mt-3 rounded-md bg-muted/50 p-3 text-sm" aria-live="polite">
                  <p>Plan: {String(impact.planAction ?? "unknown")} · {String(impact.planReason ?? "")}</p>
                  <p>Active requests: {String(impact.activeRequests ?? "unknown")} · victims: {Array.isArray(impact.victims) ? impact.victims.join(", ") || "none" : "unknown"}</p>
                  {#if impact.planDetail}<p class="mt-1 text-muted-foreground">{String(impact.planDetail)}</p>{/if}
                  {#if impact.claimBlocked}<p class="mt-1 text-destructive">A queued request has reserved this capacity.</p>{/if}
                  <div class="mt-2 flex flex-wrap gap-2">
                    <Button size="sm" disabled={busy !== "" || moveBlocked(impact)} onclick={() => confirmMove(model)}>Confirm move</Button>
                    <Button size="sm" variant="ghost" disabled={busy !== ""} onclick={() => { delete impacts[model.model]; impacts = impacts; }}>Cancel preview</Button>
                  </div>
                </div>
              {/if}
            </article>
          {:else}
            <div class="rounded-lg border p-4 text-sm text-muted-foreground">No configured local models are available for placement control.</div>
          {/each}
        </div>

        {#if status.moves.length}
          <section aria-labelledby="pending-moves-title" class="rounded-lg border p-4">
            <h4 id="pending-moves-title" class="font-semibold">Pending moves</h4>
            <ul class="mt-2 space-y-2">
              {#each status.moves as move (move.model)}
                <li class="flex flex-wrap items-center justify-between gap-2 text-sm"><span>{move.model} · {move.state} · {move.gpus.map(shortGPU).join(", ")}</span><Button size="sm" variant="outline" disabled={busy !== ""} onclick={() => cancelMove(move.model)}>Cancel move</Button></li>
              {/each}
            </ul>
          </section>
        {/if}

        <section class="rounded-lg border p-4" aria-labelledby="placement-queue-title">
          <h4 id="placement-queue-title" class="font-semibold">Active and pending requests</h4>
          {#if activeRequests.length === 0}<p class="mt-2 text-sm text-muted-foreground">No active or pending requests.</p>{:else}
            <div class="mt-3 overflow-x-auto">
              <table class="w-full min-w-[760px] text-left text-sm">
                <thead class="border-b text-xs text-muted-foreground"><tr><th class="p-2">Model / ID</th><th class="p-2">Client</th><th class="p-2">Instance / GPU</th><th class="p-2">State / reason</th><th class="p-2">Destination</th><th class="p-2"></th></tr></thead>
                <tbody class="divide-y">
                  {#each activeRequests as request (request.id)}
                    {@const instance = status.instances.find((entry) => entry.id === request.destination)}
                    <tr>
                      <td class="max-w-56 p-2"><div class="break-all font-medium">{request.model}</div><div class="text-xs text-muted-foreground">{request.id} · r{request.revision}</div></td>
                      <td class="max-w-48 break-all p-2">{request.client || "Unknown"}</td>
                      <td class="max-w-56 break-all p-2">{instance ? `${instance.id} · ${instance.gpus.map(shortGPU).join(", ")}` : request.destination || "Unknown"}</td>
                      <td class="max-w-56 p-2">{request.state}<div class="text-xs text-muted-foreground">{request.reason || "—"}</div></td>
                      <td class="p-2">
                        {#if request.state === "pending"}
                          <select class="h-8 max-w-56 rounded-md border bg-background px-2" aria-label={`New destination for ${request.id}`} value={requestTargets[request.id] ?? ""} disabled={busy !== ""} onchange={(event) => requestTargets = { ...requestTargets, [request.id]: event.currentTarget.value }}>
                            {#each requestOptions(request.model) as option (option.value)}<option value={option.value}>{option.label}</option>{/each}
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
        </section>
      </section>
    {/if}
  {/if}
{/if}
