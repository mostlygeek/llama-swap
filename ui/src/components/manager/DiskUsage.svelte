<script lang="ts">
  import { HardDrive, Check } from "@lucide/svelte";
  import StorageMeter from "../StorageMeter.svelte";
  import { diskName, type Disk } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let { picker = false }: { picker?: boolean } = $props();
</script>

{#snippet usage(d: Disk)}
  <span class="mb-2 flex items-center gap-2 font-medium">
    <HardDrive class="size-4" />{diskName(d)}
    {#if picker && m.dir === d.id}<Check class="ml-auto size-4 text-primary" />{/if}
  </span>
  <span class="block text-xs text-muted-foreground wrap-anywhere">{d.path}</span>
  {#if d.error}<span class="text-destructive">{d.error}</span>
  {:else}
    <StorageMeter freeBytes={d.freeBytes} totalBytes={d.totalBytes} margin={m.margin} />
  {/if}
{/snippet}
<div class="grid gap-3 [grid-template-columns:repeat(auto-fit,minmax(min(100%,16rem),1fr))]">
  {#each m.disks as d}
    {#if picker}
      <button
        class="rounded-lg border p-3 text-left hover:bg-muted/40 aria-pressed:border-primary aria-pressed:bg-muted/40"
        aria-pressed={m.dir === d.id}
        disabled={!!d.error || m.loading}
        onclick={() => (m.dir = d.id)}
      >
        {@render usage(d)}
      </button>
    {:else}
      <div class="rounded-lg border p-3">{@render usage(d)}</div>
    {/if}
  {:else}<p>No storage directories configured.</p>{/each}
</div>
