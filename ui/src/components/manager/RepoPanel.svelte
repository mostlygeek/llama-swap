<script lang="ts">
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { ArrowLeft, Download, LoaderCircle, Activity } from "@lucide/svelte";
  import { useManager } from "$lib/managerStore.svelte";
  import { auxiliary, bytes, diskName, hasRoom, usable, type Hit, type Repo } from "$lib/manager";
  import { ggufSuggestions, repoEmptyMessage } from "$lib/repoSuggestions";
  import DiskUsage from "./DiskUsage.svelte";
  import EstimateSettings from "./EstimateSettings.svelte";
  import EstimateCard from "./EstimateCard.svelte";
  const m = useManager();
  let { repo }: { repo: Repo } = $props();
  let choices = $derived(repo.quants?.filter((q) => !q.mmproj) ?? []);
  let visible = $derived(
    choices.filter((q) => (m.showAux || !auxiliary(q.name)) && q.name.toLowerCase().includes(m.filter.toLowerCase())),
  );
  let full = $derived(!hasRoom(m.disk, 0, m.margin));
  let suggestions = $state<Hit[]>([]);
  $effect(() => {
    const current = repo;
    suggestions = [];
    if (current.quants?.length) return;
    let active = true;
    void ggufSuggestions(current.repo, (path) => m.suggestionAPI(path)).then((hits) => {
      if (active) suggestions = hits;
    });
    return () => { active = false; };
  });
  import Why from "./Why.svelte";
</script>

<div class="space-y-4">
  <div class="flex flex-wrap items-center gap-3">
    <Button
      variant="outline"
      size="sm"
      disabled={m.loading}
      onclick={() => {
        m.repo = undefined;
        m.error = "";
      }}
    >
      <ArrowLeft />Back
    </Button>
    <h4 class="font-semibold wrap-anywhere">{repo.repo}</h4>
  </div>
  <DiskUsage picker />
  <EstimateSettings />
  <div class="flex flex-wrap items-center gap-3">
    <Input
      class="min-w-44 flex-1"
      placeholder="Filter quantizations"
      aria-label="Filter quantizations"
      bind:value={m.filter}
    />
    {#if choices.some((q) => auxiliary(q.name))}
      <Button size="sm" variant="outline" aria-pressed={m.showAux} onclick={() => (m.showAux = !m.showAux)}>
        {m.showAux ? "Hide" : "Show"} MTP and DFlash files
      </Button>
    {/if}
  </div>
  <div class="divide-y rounded-lg border">
    {#each visible as q (q.name)}
      {@const estimate = m.estimates[m.estimateKey(q.name)]}
      {@const size = q.size + (m.projection?.size ?? 0)}
      {@const count = q.files.length + (m.projection?.files.length ?? 0)}
      <div class="space-y-3 p-3">
        <div class="flex flex-wrap items-center gap-3">
          <div class="w-full sm:min-w-40 sm:flex-1">
            <div class="font-medium wrap-anywhere">{q.name} {auxiliary(q.name) ? "(auxiliary)" : ""}</div>
            <span class="text-xs text-muted-foreground">{bytes(size)} · {count} {count === 1 ? "file" : "files"}</span>
          </div>
          <Why why={m.invalid ? "Fix the context value first" : ""}>
            <Button size="sm" variant="outline" disabled={m.loading || m.invalid} onclick={() => m.estimate(q.name)}>
              {#if m.estimating === q.name}<LoaderCircle class="animate-spin" />Estimating{:else}<Activity />Estimate{/if}
            </Button>
          </Why>
          <Why why={full ? "This disk is already below its free-space margin; pick another disk" : ""}>
            <Button size="sm" disabled={m.loading || full} onclick={() => m.download(q.name)}>
              <Download />{full ? "No space" : "Download"}
            </Button>
          </Why>
        </div>
        {#if m.disk && !hasRoom(m.disk, size, m.margin)}
          {@const other = m.disks.find((d) => d.id !== m.dir && hasRoom(d, size, m.margin))}
          <p class="flex flex-wrap items-center gap-2 text-xs text-amber-700 dark:text-amber-400">
            Does not fit on {diskName(m.disk)}: needs {bytes(size)}, {bytes(usable(m.disk, m.margin))} usable{m.margin
              ? ` (${m.margin}% kept free)`
              : ""}.
            {#if !full}Only a partial download already on this disk can still finish.{/if}
            {#if other}
              <Button size="sm" variant="outline" onclick={() => (m.dir = other.id)}>Use {diskName(other)}</Button>
            {/if}
          </p>
        {/if}
        {#if estimate}<EstimateCard {estimate} />{/if}
      </div>
    {:else}
      <div class="space-y-2 p-4">
        <p>{repoEmptyMessage(repo, m.filter)}</p>
        {#if repo.quants?.length && m.filter}
          <Button size="sm" variant="outline" onclick={() => (m.filter = "")}>Clear filter</Button>
        {/if}
        {#if suggestions.length}
          <p>GGUF repositories for this model:</p>
          {#each suggestions as hit (hit.id)}
            <button class="block text-left underline" disabled={m.loading} onclick={() => m.search(hit.id)}>{hit.id}</button>
          {/each}
        {/if}
      </div>
    {/each}
  </div>
</div>
