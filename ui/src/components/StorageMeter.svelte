<script lang="ts">
  import { bytes } from "$lib/manager";
  let { freeBytes, totalBytes, margin, showUsed = false }: {
    freeBytes: number;
    totalBytes: number;
    margin?: number;
    showUsed?: boolean;
  } = $props();
</script>

{#if totalBytes <= 0}
  <span class="text-xs text-muted-foreground">Capacity unavailable</span>
{:else}
<span class="text-xs tabular-nums">
  {bytes(showUsed ? totalBytes - freeBytes : freeBytes)} {showUsed ? "used" : "free"} of {bytes(totalBytes)}{margin === undefined ? "" : " · " + margin + "% reserved"}
</span>

  <span class="mt-2 block h-1.5 overflow-hidden rounded-full bg-muted">
    <span class="block h-full bg-foreground/60" style:width={100 * (1 - freeBytes / totalBytes) + "%"}></span>
  </span>
{/if}
