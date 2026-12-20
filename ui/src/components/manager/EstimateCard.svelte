<script lang="ts">
  import { memoryParts, type Estimate } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let { estimate: e }: { estimate: Estimate } = $props();
  let parts = $derived(memoryParts(e));
  const fits = { ok: "Fits", tight: "Tight", no: "Does not fit" };
  const gib = (n: number) =>
    n.toLocaleString(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 }) + " GiB";
</script>

{#snippet meter(title: string, n: number, max: number)}
  <div class="min-w-40 flex-1">
    <div class="flex justify-between gap-2"><strong>{title}</strong><span>{gib(n)} / {max > 0 ? gib(max) : "Unknown capacity"}</span></div>
    {#if max > 0}
    <div class="mt-1.5 h-1.5 overflow-hidden rounded-full bg-muted">
      <div
        class="h-full {n > max ? 'bg-destructive' : n > max * 0.9 ? 'bg-amber-500' : 'bg-emerald-500'}"
        style:width={Math.min(100, (n / max) * 100) + "%"}
      ></div>
    </div>
    {/if}
  </div>
{/snippet}
{#snippet allocation(row: { weights: number; kv: number; projector: number }, cpu: boolean)}
  <dt class="font-semibold">{cpu ? "RAM" : "VRAM"}</dt>
  <dd>
    Weights {gib(row.weights)}{cpu ? (e.cpuMapped ? " memory-mapped" : " in RAM") : ""} · KV {gib(row.kv)}
    {#if row.projector > 0}
      · Projector {gib(row.projector)}{/if}
    {#if cpu && parts.hostCopy > 0}
      · Copy of GPU tables {gib(parts.hostCopy)}{/if}
    {#if cpu}
      · Runtime {gib(parts.runtime)}{:else}
      · Compute buffer {gib(parts.gpu.compute)}{/if}
  </dd>
{/snippet}
<section aria-label="Memory estimate" class="space-y-3 rounded-md bg-muted/40 p-3 text-xs wrap-anywhere">
  <div class="flex flex-wrap items-center gap-4">
    <strong
      class={e.fit === "ok"
        ? "text-emerald-700 dark:text-emerald-400"
        : e.fit === "tight"
          ? "text-amber-700 dark:text-amber-400"
          : "text-destructive"}
    >
      {fits[e.fit]}
    </strong>
    {#if m.status}
      {@render meter("VRAM per GPU", e.vramGiB, m.status.vramGiB)}
      {@render meter("RAM", e.ramGiB, m.status.ramGiB)}
    {/if}
  </div>
  <p class="text-muted-foreground">VRAM fit is compared against one GPU, not the combined memory of all cards.</p>
  <div>
    {e.arch} · {gib(e.weightsGiB)} of weights · {e.gpuLayers}/{e.layers} layers on GPU · {e.ctx.toLocaleString()} tokens ·
    {e.kvType}
  </div>
  {#if e.trainCtx > 0}
    <p>GGUF training context: {e.trainCtx.toLocaleString()} tokens. Memory use above is for {e.ctx.toLocaleString()} tokens.</p>
  {/if}
  <dl class="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2">
    {@render allocation(parts.gpu, false)}
    {@render allocation(parts.cpu, true)}
    <dd class="col-start-2 -mt-1 text-muted-foreground">
      Runtime memory stays on the host. Input tables and the KV cache follow the placement shown below.
    </dd>
    {#if parts.lazy > 0}
      <dt class="font-semibold">Disk</dt>
      <dd>Per-layer embeddings {gib(parts.lazy)}, read on demand; the pages it caches use some RAM while needed</dd>
    {/if}
  </dl>
  {#if e.cpuTensors?.length}
    <details>
      <summary class="cursor-pointer font-medium">Tensors in RAM ({e.cpuTensors.length})</summary>
      <ul class="mt-1 max-h-44 overflow-y-auto font-mono">
        {#each e.cpuTensors as tensor}<li>{tensor}</li>{/each}
      </ul>
    </details>
  {/if}
  <p class="text-muted-foreground">
    Placement from template {m.template}: <code>{e.placement?.join(" · ") || "No placement flags reported"}</code>
  </p>
  {#each e.reasons ?? [] as reason}<p>{reason}</p>{/each}
</section>
