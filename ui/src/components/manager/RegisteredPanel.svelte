<script lang="ts">
  import { Pencil } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import { groupModelsByClass, modelClassLabels } from "$lib/modelClasses";
  import { models } from "../../stores/api";
  import * as Dialog from "$lib/components/ui/dialog";
  const m = useManager();
  let query = $state("");
  let convertId = $state("");
  let convertMode = $state<"auto"|"fixed">("auto");
  let convertPools = $state<Record<string,string>>({});
  let convertPreview = $state<{ diff: string; configSha: string; planSha: string }>();
  function beginConvert(id: string, mode: "auto"|"fixed") {
    convertId=id;convertMode=mode;convertPools={};convertPreview=undefined;
    for (const gpu of m.status?.gpus ?? []) convertPools[gpu.uuid]=m.status?.gpuPoolAssignments?.[gpu.uuid] ?? "";
  }
  const filtered = $derived(m.registered.filter((id) => id.toLowerCase().includes(query.trim().toLowerCase())));
  // Same sections as the Models list. An ID missing from /v1/models (unlisted)
  // has no capability flags and lands in Chat, as it would there.
  const groups = $derived.by(() => {
    const byId = new Map($models.filter((x) => !x.peerID).map((x) => [x.id, x]));
    const items = filtered.map((id) => ({ ...byId.get(id), id }));
    return groupModelsByClass(items).filter((g) => g.models.length > 0);
  });
</script>

<div class="space-y-3">
  {#if m.status?.fitSelectorAvailable === false}<p class="rounded-md border p-3 text-sm text-muted-foreground">Automatic GPU sets are unavailable: {m.status.fitSelectorReason}</p>{/if}
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h4 class="font-semibold">Registered models ({m.registered.length})</h4>
    <Input class="sm:max-w-xs" aria-label="Filter registered models" placeholder="Filter by model ID" bind:value={query} />
  </div>
  {#each groups as group (group.class)}
    <section class="space-y-1">
      <h5 class="text-sm font-medium text-muted-foreground">{modelClassLabels[group.class]} ({group.models.length})</h5>
      <div class="divide-y rounded-lg border">
        {#each group.models as { id } (id)}
          {@const gpuSet = m.status?.gpuSets?.find((set) => set.id === id)}
          {#if gpuSet}
            <details class="p-3">
              <summary class="flex cursor-pointer flex-wrap items-center gap-3">
                <a class="min-w-0 flex-1 font-medium wrap-anywhere hover:underline" href={"#/models/" + encodeURIComponent(id)} onclick={(event) => event.stopPropagation()}>{id}</a>
                <span class="text-xs text-muted-foreground">{gpuSet.copies.length} GPU copies</span>
                <Button size="sm" variant="outline" disabled={m.loading} onclick={(event) => { event.preventDefault(); event.stopPropagation(); m.edit(id); }}><Pencil />Edit set</Button>
                <Button size="sm" variant="outline" disabled={m.loading} onclick={(event) => { event.preventDefault(); event.stopPropagation(); beginConvert(id,"fixed"); }}>Convert to fixed GPU</Button>
              </summary>
              <div class="mt-3 space-y-2 border-l pl-4">
                {#each gpuSet.copies as copy (copy.id)}
                  <div class="flex flex-wrap items-center gap-2 text-sm">
                    <a class="flex-1 font-medium hover:underline" href={"#/models/" + encodeURIComponent(copy.id)}>{copy.id}</a>
                    <span class="text-muted-foreground">{copy.gpu || copy.uuid}</span>
                    <span>{copy.loaded ? "Loaded" : "Idle"}</span>
                    {#if !copy.gpu}<span class="text-destructive">Configured GPU UUID is not detected</span>
                    {:else if !copy.fits}<span class="text-destructive">Reserved pool capacity exceeds detected GPU VRAM</span>{/if}
                  </div>
                {/each}
              </div>
            </details>
          {:else}
            <div class="flex items-center gap-3 p-3">
              <a class="min-w-0 flex-1 font-medium wrap-anywhere hover:underline" href={"#/models/" + encodeURIComponent(id)}>{id}</a>
              {#if m.status?.running?.includes(id)}<span class="text-xs text-muted-foreground">Loaded</span>{/if}
              <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.edit(id)}><Pencil />Edit</Button>
              {#if m.status?.fitSelectorAvailable && m.status.gpus?.length}
                <Button size="sm" variant="outline" disabled={m.loading} onclick={() => beginConvert(id,"auto")}>Convert to all GPUs</Button>
              {/if}
            </div>
          {/if}
        {/each}
      </div>
    </section>
  {:else}
    <p class="rounded-lg border p-4 text-muted-foreground">{query ? "No matching models." : "No registered models."}</p>
  {/each}
</div>
{#if convertId}
  <Dialog.Root open={true} onOpenChange={(open) => { if (!open && !m.loading) convertId=""; }}>
    <Dialog.Content class="max-h-[90dvh] overflow-auto sm:max-w-xl">
      <Dialog.Header><Dialog.Title>{convertMode === "auto" ? "Convert to automatic GPU set" : "Convert to fixed GPU"}</Dialog.Title><Dialog.Description>{convertId}</Dialog.Description></Dialog.Header>
      {#if convertMode === "auto"}
        {#if m.status?.gpus?.length === 1}<p class="text-sm text-muted-foreground">Only one GPU was detected. The selector will have one target.</p>{/if}
        <div class="space-y-3">
          {#each m.status?.gpus ?? [] as gpu (gpu.uuid)}
            <label class="grid gap-1.5">GPU {gpu.index} · {gpu.name} · {gpu.uuid}
              <select class="h-9 rounded-md border bg-background px-3" bind:value={convertPools[gpu.uuid]}>
                <option value="">Choose capacity pool</option>
                {#each Object.keys(m.status?.capacityPools ?? {}) as pool}<option value={pool}>{pool}</option>{/each}
              </select>
            </label>
          {/each}
        </div>
      {:else}<p>The first configured GPU copy becomes the fixed model. Other copies and the set selectors are removed.</p>{/if}
      {#if convertPreview}<section class="space-y-2"><h4 class="font-medium">Configuration diff</h4><pre class="max-h-72 overflow-auto rounded-md border bg-muted p-3 text-xs">{convertPreview.diff}</pre></section>{/if}
      <Dialog.Footer>
        <Button variant="outline" disabled={m.loading} onclick={() => { convertId="";convertPreview=undefined; }}>Cancel</Button>
        {#if convertPreview}
          <Button disabled={m.loading} onclick={() => m.convertGPUSet(convertId,convertMode,convertPreview!,convertPools).then(() => { convertId="";convertPreview=undefined; })}>Apply conversion</Button>
        {:else}
          <Button disabled={m.loading || convertMode === "auto" && (m.status?.gpus?.length ?? 0) === 0 || convertMode === "auto" && (m.status?.gpus ?? []).some((gpu) => !convertPools[gpu.uuid])} onclick={() => m.previewGPUSet(convertId,convertMode,convertPools,(plan) => convertPreview=plan)}>Review conversion</Button>
        {/if}
      </Dialog.Footer>
    </Dialog.Content>
  </Dialog.Root>
{/if}
