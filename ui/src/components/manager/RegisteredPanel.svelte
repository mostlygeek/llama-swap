<script lang="ts">
  import { onMount } from "svelte";
  import { Pencil } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import { groupModelsByClass, modelClassLabels } from "$lib/modelClasses";
  import { models } from "../../stores/api";
  import * as Dialog from "$lib/components/ui/dialog";
  import Message from "./Message.svelte";
  const m = useManager();
  onMount(() => { void m.loadMergeSuggestions(); });
  let query = $state("");
  let mergeOpen = $state(false);
  let mergeIDs = $state<string[]>([]);
  let mergeCanonical = $state("");
  const filtered = $derived(m.registered.filter((id) => id.toLowerCase().includes(query.trim().toLowerCase())));
  // Same sections as the Models list. An ID missing from /v1/models (unlisted)
  // has no capability flags and lands in Chat, as it would there.
  const groups = $derived.by(() => {
    const byId = new Map($models.filter((x) => !x.peerID).map((x) => [x.id, x]));
    const items = filtered.map((id) => ({ ...byId.get(id), id }));
    return groupModelsByClass(items).filter((g) => g.models.length > 0);
  });
  function prepareSuggestion(canonical: string, others: string[]) {
    mergeCanonical = canonical;
    mergeIDs = [canonical, ...others];
    m.mergePreview = undefined;
    mergeOpen = true;
    void m.previewMerge(canonical, others);
  }
</script>

<div class="space-y-3">
  <div class="flex flex-wrap items-center justify-between gap-2">
    <h4 class="font-semibold">Registered models ({m.registered.length})</h4>
    <Input class="sm:max-w-xs" aria-label="Filter registered models" placeholder="Filter by model ID" bind:value={query} />
  </div>
  {#if mergeIDs.length >= 2}
    <Button size="sm" variant="outline" disabled={m.loading} onclick={() => { mergeCanonical = mergeIDs[0]; m.mergePreview = undefined; mergeOpen = true; }}>Unir registros compatibles ({mergeIDs.length})</Button>
  {/if}
  {#if m.mergeSuggestions.length}
    <section class="rounded-lg border p-3" aria-label="Compatible registrations">
      <h5 class="font-medium">Compatible registrations</h5>
      <ul class="mt-2 space-y-2">{#each m.mergeSuggestions as suggestion (`${suggestion.canonical}:${suggestion.others.join(",")}`)}
        <li class="flex flex-wrap items-center justify-between gap-2 text-sm"><span>{suggestion.canonical} + {suggestion.others.join(", ")} share compatible launch settings.</span><Button size="sm" variant="outline" disabled={m.loading} onclick={() => prepareSuggestion(suggestion.canonical, suggestion.others)}>Preview merge</Button></li>
      {/each}</ul>
    </section>
  {/if}
  {#each groups as group (group.class)}
    <section class="space-y-1">
      <h5 class="text-sm font-medium text-muted-foreground">{modelClassLabels[group.class]} ({group.models.length})</h5>
      <div class="divide-y rounded-lg border">
        {#each group.models as { id } (id)}
          <div class="flex items-center gap-3 p-3">
            <input aria-label={`Select ${id} to merge`} type="checkbox" checked={mergeIDs.includes(id)} onchange={(event) => { mergeIDs = event.currentTarget.checked ? [...mergeIDs, id] : mergeIDs.filter((selected) => selected !== id); m.mergePreview = undefined; }} />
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
  <Dialog.Root bind:open={mergeOpen} onOpenChange={(open) => { mergeOpen = open; if (!open) m.mergePreview = undefined; }}>
    <Dialog.Content class="max-h-[90dvh] overflow-auto sm:max-w-2xl">
      <Dialog.Header>
        <Dialog.Title>Unir registros compatibles</Dialog.Title>
        <Dialog.Description>Keep every selected client name as an alias of one server process. Both names share the process’s two parallel slots. Models with different context, KV cache, parallel slots or projector will be refused.</Dialog.Description>
      </Dialog.Header>
      <label class="grid gap-1.5 text-sm">Keep this model name
        <select class="h-9 rounded-md border bg-background px-3" bind:value={mergeCanonical} onchange={() => m.mergePreview = undefined}>
          {#each mergeIDs as id}<option value={id}>{id}</option>{/each}
        </select>
      </label>
      <Message />
      {#if m.mergePreview}<pre class="max-h-72 overflow-auto rounded-md border bg-muted p-3 text-xs">{m.mergePreview.diff}</pre>{/if}
      <Dialog.Footer>
        <Button variant="outline" disabled={m.loading} onclick={() => void m.previewMerge(mergeCanonical, mergeIDs.filter((id) => id !== mergeCanonical))}>Preview merge</Button>
        {#if m.mergePreview}<Button disabled={m.loading} onclick={() => void m.applyMerge()}>Apply merge when idle</Button>{/if}
        <Button variant="ghost" disabled={m.loading} onclick={() => { mergeOpen = false; m.mergePreview = undefined; }}>Cancel</Button>
      </Dialog.Footer>
    </Dialog.Content>
  </Dialog.Root>
</div>
