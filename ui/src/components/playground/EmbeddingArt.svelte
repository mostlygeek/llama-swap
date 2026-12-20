<script lang="ts">
  import * as Select from "$lib/components/ui/select/index.js";
  import type { EmbeddingArtwork } from "../../lib/embeddingThemes";
  import { persistentStore } from "../../stores/persistent";
  import EmbeddingArtCanvas from "./EmbeddingArtCanvas.svelte";

  // three.js is large, so only load it once someone opens this view.
  const pictures = {
    bouquet: { label: "Bouquet", load: () => import("../../lib/embeddingBouquetScene") },
    forest: { label: "Forest", load: () => import("../../lib/embeddingForestScene") },
    city: { label: "City", load: () => import("../../lib/embeddingCityScene") },
  };
  type Picture = keyof typeof pictures;

  let { artwork, hasComparison, split, loading, comparisonLoading }: {
    artwork?: () => Promise<EmbeddingArtwork>;
    hasComparison: boolean;
    split: boolean;
    loading: boolean;
    comparisonLoading: boolean;
  } = $props();

  const helpId = $props.id();
  const pictureStore = persistentStore<Picture>("playground-embeddings-picture", "bouquet");
  let picture = $derived(Object.hasOwn(pictures, $pictureStore) ? $pictureStore : "bouquet");
</script>

<div class="relative grid min-h-72 flex-1 gap-2 {split ? 'grid-cols-2' : 'grid-cols-1'}">
  <EmbeddingArtCanvas
    {artwork}
    {picture}
    {helpId}
    load={pictures[picture].load}
    label={split ? "Embedding A" : undefined}
    placeholder={loading ? "Embedding..." : "Embed text to visualize it."}
  />
  {#if split}
    <EmbeddingArtCanvas
      artwork={hasComparison ? artwork : undefined}
      comparison
      {picture}
      {helpId}
      load={pictures[picture].load}
      label="Embedding B"
      placeholder={comparisonLoading ? "Embedding..." : "Embed a second text to compare."}
    />
  {/if}
  {#if artwork}
    <div class="absolute top-2 left-2 z-10">
      <Select.Root type="single" value={picture} onValueChange={(v) => v && pictureStore.set(v as Picture)}>
        <Select.Trigger class="bg-background/80 dark:bg-background/80 h-8 w-32" aria-label="Visualization style">
          {pictures[picture].label}
        </Select.Trigger>
        <Select.Content>
          {#each Object.entries(pictures) as [value, { label }] (value)}
            <Select.Item {value}>{label}</Select.Item>
          {/each}
        </Select.Content>
      </Select.Root>
    </div>
  {/if}
</div>
{#if artwork}
  <div id={helpId} class="text-muted-foreground pt-2 text-center text-xs">
    Rotate with drag or arrow keys · Zoom with scroll, pinch, or +/−
  </div>
{/if}
