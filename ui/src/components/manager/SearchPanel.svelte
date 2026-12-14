<script lang="ts">
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { Search, LoaderCircle, Download } from "@lucide/svelte";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
</script>

<form
  class="mb-4 flex flex-wrap gap-2"
  onsubmit={(e) => {
    e.preventDefault();
    m.search();
  }}
>
  <Input
    class="min-w-44 flex-1"
    aria-label="Search Hugging Face"
    placeholder="Model name, owner/repo or Hugging Face URL"
    bind:value={m.query}
  />
  <select class="h-9 rounded-md border border-input bg-background px-3" aria-label="Sort by" bind:value={m.sort}>
    <option value="downloads">Most downloaded</option><option value="lastModified">Recently updated</option><option
      value="likes"
    >
      Most liked
    </option>
  </select>
  <Button type="submit" disabled={m.loading}>
    {#if m.loading}<LoaderCircle class="animate-spin" />{:else}<Search />{/if}Search
  </Button>
</form>
{#if m.hits?.length}
  <div class="divide-y rounded-lg border">
    {#each m.hits as hit}
      <button
        class="flex w-full flex-wrap items-center justify-between gap-2 p-3 text-left hover:bg-muted/60"
        disabled={m.loading}
        onclick={() => m.search(hit.id)}
      >
        <span class="font-medium wrap-anywhere">{hit.id}</span>
        <span class="flex items-center gap-2 text-xs text-muted-foreground">
          <Download class="size-3.5" />{hit.downloads.toLocaleString()} downloads · {hit.likes.toLocaleString()} likes
        </span>
      </button>
    {/each}
  </div>
{:else}
  <div class="rounded-lg border border-dashed p-8 text-center text-muted-foreground">
    <Search class="mx-auto mb-3 size-6" />
    {m.hits
      ? "No results. Try a different model name."
      : "Search GGUF repositories to compare file sizes and estimate memory before downloading."}
  </div>
{/if}
