<script lang="ts">
  import { Pencil } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import { groupModelsByClass, modelClassLabels } from "$lib/modelClasses";
  import { models } from "../../stores/api";
  const m = useManager();
  let query = $state("");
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
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h4 class="font-semibold">Registered models ({m.registered.length})</h4>
    <Input class="sm:max-w-xs" aria-label="Filter registered models" placeholder="Filter by model ID" bind:value={query} />
  </div>
  {#each groups as group (group.class)}
    <section class="space-y-1">
      <h5 class="text-sm font-medium text-muted-foreground">{modelClassLabels[group.class]} ({group.models.length})</h5>
      <div class="divide-y rounded-lg border">
        {#each group.models as { id } (id)}
          <div class="flex items-center gap-3 p-3">
            <a class="min-w-0 flex-1 font-medium wrap-anywhere hover:underline" href={"#/models/" + encodeURIComponent(id)}>{id}</a>
            {#if m.status?.running?.includes(id)}<span class="text-xs text-muted-foreground">Loaded</span>{/if}
            <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.edit(id)}><Pencil />Edit</Button>
          </div>
        {/each}
      </div>
    </section>
  {:else}
    <p class="rounded-lg border p-4 text-muted-foreground">{query ? "No matching models." : "No registered models."}</p>
  {/each}
</div>
