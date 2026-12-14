<script lang="ts">
  import type { Snippet } from "svelte";
  // Disabled buttons ignore the pointer, so the reason lives on a wrapper.
  let { why, children }: { why: string; children: Snippet } = $props();
</script>

<span class="inline-flex flex-col gap-1">
  {@render children()}
  {#if why}<span class="max-w-56 text-xs text-muted-foreground">{why}</span>{/if}
</span>
