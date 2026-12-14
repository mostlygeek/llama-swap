<script lang="ts">
  import { Button } from "$lib/components/ui/button";
  import { contextOptions } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let estimate = $derived(m.estimates[m.registrationKey]);
  let trained = $derived(estimate?.trainCtx ?? m.checkedContext);
</script>

{#if m.tpl}
  <section class="space-y-2 rounded-md border p-3 text-xs" aria-label="Context options">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <strong>Context options</strong>
      {#if m.registrationKey}
        <Button size="sm" variant="outline" disabled={m.loading || m.invalid} onclick={() => m.checkContext()}>
          Check on Hugging Face
        </Button>
      {/if}
    </div>
    {#if trained}
      <p>GGUF training context: {trained.toLocaleString()} tokens. The full window may exceed available memory.</p>
      {#if m.ctx > trained}<p role="alert" class="text-amber-600">Above the training context.</p>{/if}
    {:else if trained === 0}
      <p>The remote GGUF does not specify a training context.</p>
    {:else if m.registrationKey}
      <p>Check the remote GGUF header for the training context and estimated memory use.</p>
    {:else}
      <p>No Hugging Face repository identified. Only the template limits are available.</p>
    {/if}
    <div class="flex flex-wrap gap-1">
      {#each contextOptions(m.tpl.maxCtx, trained ?? 0) as n}
        <Button
          size="sm"
          variant={m.ctx === n ? "default" : "outline"}
          aria-pressed={m.ctx === n}
          disabled={m.loading}
          onclick={() => {
            m.ctx = n;
            if (trained !== undefined) void m.checkContext();
          }}
        >{n.toLocaleString()}</Button>
      {/each}
    </div>
    <div aria-live="polite">
      {#if estimate}
        <p class:text-destructive={estimate.fit === "no"}>
          {estimate.fit === "ok" ? "Fits" : estimate.fit === "tight" ? "Tight" : "Does not fit"}
          at {estimate.ctx.toLocaleString()} tokens · VRAM {estimate.vramGiB.toFixed(2)} GiB · RAM {estimate.ramGiB.toFixed(2)} GiB
        </p>
        {#each estimate.reasons ?? [] as reason}<p class="wrap-anywhere">{reason}</p>{/each}
      {:else if trained !== undefined}
        <p>Check again to estimate memory for these settings.</p>
      {/if}
    </div>
  </section>
{/if}
