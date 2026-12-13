<script lang="ts">
  import { Pencil } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let query = $state("");
  const filtered = $derived(m.registered.filter((id) => id.toLowerCase().includes(query.trim().toLowerCase())));
</script>

<div class="space-y-3">
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h4 class="font-semibold">Registered models ({m.registered.length})</h4>
    <Input class="sm:max-w-xs" aria-label="Filter registered models" placeholder="Filter by model ID" bind:value={query} />
  </div>
  <div class="divide-y rounded-lg border">
    {#each filtered as id (id)}
      <div class="flex items-center gap-3 p-3">
        <a class="min-w-0 flex-1 font-medium wrap-anywhere hover:underline" href={"#/models/" + encodeURIComponent(id)}>{id}</a>
        {#if m.status?.running?.includes(id)}<span class="text-xs text-muted-foreground">Loaded</span>{/if}
        <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.edit(id)}><Pencil />Edit</Button>
      </div>
    {:else}
      <p class="p-4 text-muted-foreground">{query ? "No matching models." : "No registered models."}</p>
    {/each}
  </div>
</div>
