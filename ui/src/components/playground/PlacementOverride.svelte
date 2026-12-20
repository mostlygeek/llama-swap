<script lang="ts">
  import { onMount } from "svelte";
  import { fetchManualPlacement, placementRevision, playgroundEffectiveInstance, playgroundGPUOverride, playgroundOverrideReset } from "../../stores/manualPlacement";
  import { playgroundModels } from "../../stores/api";
  import { PlacementAPIError } from "../../stores/manualPlacement";
  import type { ManualPlacementStatus } from "../../lib/types";

  let { model, disabled = false }: { model: string; disabled?: boolean } = $props();
  let status = $state<ManualPlacementStatus | null>(null);
  let unavailable = $state(false);
  let forbidden = $state(false);
  let mode = $state("policy");
  let gpu = $state("");
  let instance = $state("");
  let failed = $state("");
  let epoch = 0;
  let priorModel = $state<string | null>(null);
  const gpuLabel = (uuid: string) => {
    const index = status?.gpus.findIndex((device) => device.uuid === uuid) ?? -1;
    const abbreviated = uuid.length > 14 ? `${uuid.slice(0, 8)}…${uuid.slice(-4)}` : uuid;
    return index < 0 ? abbreviated : `GPU ${index} · ${abbreviated}`;
  };

  let canonicalModel = $derived($playgroundModels.find((entry) => entry.id === model || entry.aliases?.includes(model))?.id ?? model);
  let modelConfig = $derived(status?.models.find((entry) => entry.model === canonicalModel));
  let modelInstances = $derived(status?.instances.filter((entry) => entry.model === canonicalModel && !entry.draining) ?? []);
  let effective = $derived($playgroundEffectiveInstance
    ? status?.instances.find((entry) => entry.id === $playgroundEffectiveInstance)
    : undefined);

  async function load() {
    const request = ++epoch;
    try {
      const next = await fetchManualPlacement();
      if (request !== epoch) return;
      status = next;
      unavailable = next === null;
      forbidden = false;
      failed = "";
      if (mode === "split" && (modelConfig?.splitGPUs.length ?? 0) < 2) chooseMode("policy");
      if (mode === "instance" && !modelInstances.some((entry) => entry.id === instance)) chooseMode("policy");
    } catch (cause) {
      if (request !== epoch) return;
      unavailable = false;
      forbidden = cause instanceof PlacementAPIError && cause.status === 403;
      failed = forbidden ? "403: placement controls require operator access; a GPU override requires a credential with allowHeaderFlag: gpu." : cause instanceof Error ? cause.message : "Placement status unavailable.";
    }
  }

  function chooseMode(next: string) {
    mode = next;
    if (next === "prefer" || next === "force") gpu ||= status?.gpus[0]?.uuid ?? "";
    if (next === "instance") instance ||= modelInstances[0]?.id ?? "";
    updateHeader();
  }

  function updateHeader() {
    let value = "";
    if (mode === "auto") value = "auto";
    if (mode === "prefer" || mode === "force") value = gpu ? `${mode}:${gpu}` : "";
    if (mode === "split") value = modelConfig && modelConfig.splitGPUs.length > 1 ? `split:${modelConfig.splitGPUs.join(",")}` : "";
    if (mode === "instance") value = instance ? `instance:${instance}` : "";
    playgroundGPUOverride.set(value);
  }

  $effect(() => {
    canonicalModel;
    if (priorModel === null) {
      priorModel = model;
    } else if (model !== priorModel) {
      priorModel = model;
      mode = "policy";
      playgroundGPUOverride.set("");
    }
    status?.instances;
    if (mode === "instance" && !modelInstances.some((entry) => entry.id === instance)) {
      instance = modelInstances[0]?.id ?? "";
      updateHeader();
    }
  });

  onMount(() => {
    let active = true;
    let firstRevision = true;
    const unsubscribe = placementRevision.subscribe(() => {
      if (firstRevision) { firstRevision = false; return; }
      if (active) void load();
    });
    let firstReset = true;
    const unsubscribeReset = playgroundOverrideReset.subscribe(() => {
      if (firstReset) { firstReset = false; return; }
      mode = "policy";
    });
    void load();
    const timer = setInterval(() => { if (document.visibilityState === "visible") void load(); }, 5000);
    return () => { active = false; unsubscribe(); unsubscribeReset(); clearInterval(timer); epoch++; playgroundGPUOverride.set(""); };
  });
</script>

{#if !unavailable}
  <div class="min-w-0 flex-1 space-y-1">
    {#if forbidden}
      <p class="max-w-56 text-xs text-destructive" role="alert">{failed}</p>
    {:else if status}
      <label class="sr-only" for="playground-gpu-mode">GPU destination for next Playground request</label>
      <select id="playground-gpu-mode" class="h-9 w-full min-w-0 rounded-md border bg-background px-2 text-sm" bind:value={mode} disabled={disabled || status.gpus.length === 0} onchange={(event) => chooseMode(event.currentTarget.value)}>
        <option value="policy">Model policy</option>
        <option value="auto">Auto</option>
        <option value="prefer" disabled={status.gpus.length === 0}>Prefer GPU</option>
        <option value="force" disabled={status.gpus.length === 0}>Force GPU</option>
        {#if (modelConfig?.splitGPUs.length ?? 0) > 1}<option value="split">Split model</option>{/if}
        {#if modelInstances.length > 0}<option value="instance">Specific instance</option>{/if}
      </select>
      {#if mode === "prefer" || mode === "force"}
        <label class="sr-only" for="playground-gpu-target">Target GPU</label>
        <select id="playground-gpu-target" class="h-8 w-full min-w-0 rounded-md border bg-background px-2 text-xs" bind:value={gpu} disabled={disabled} onchange={updateHeader}>
          {#each status.gpus as device (device.uuid)}<option value={device.uuid} title={device.uuid}>{gpuLabel(device.uuid)}</option>{/each}
        </select>
      {:else if mode === "instance"}
        <label class="sr-only" for="playground-instance-target">Target model instance</label>
        <select id="playground-instance-target" class="h-8 w-full min-w-0 rounded-md border bg-background px-2 text-xs" bind:value={instance} disabled={disabled} onchange={updateHeader}>
          {#each modelInstances as item (item.id)}<option value={item.id} title={item.gpus.join(", ")}>{item.id} · {item.gpus.map(gpuLabel).join(", ")}</option>{/each}
        </select>
      {:else if mode === "split"}
        <p class="text-xs text-muted-foreground" title={modelConfig?.splitGPUs.join(", ")}>Configured split: {modelConfig?.splitGPUs.map(gpuLabel).join(" + ")}</p>
      {/if}
      {#if $playgroundEffectiveInstance}
        <p class="truncate text-xs text-muted-foreground" title={effective?.gpus.join(", ") ?? $playgroundEffectiveInstance}>Served by: {$playgroundEffectiveInstance}{effective ? ` · ${effective.gpus.map(gpuLabel).join(", ")}` : " · GPU details refreshing"}</p>
      {/if}
      <p class="hidden text-xs text-muted-foreground xl:block">GPU overrides apply to the next text chat request only; Model policy follows the saved default. A credential with allowHeaderFlag: gpu is required.</p>
    {:else if failed}
      <p class="max-w-56 text-xs text-destructive" role="alert">{failed}</p>
    {/if}
  </div>
{/if}
