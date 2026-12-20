<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import RegistrationContext from "./RegistrationContext.svelte";
  import EstimateCard from "./EstimateCard.svelte";
  import EstimateSettings from "./EstimateSettings.svelte";
  const m = useManager();
  let busy = $derived(!!m.status?.running?.length || !!m.running.length);
</script>

<Dialog.Header>
  <Dialog.Title>{m.plan ? "Review registration" : "Register model"}</Dialog.Title>
  <Dialog.Description class="wrap-anywhere">{m.selected?.path}</Dialog.Description>
</Dialog.Header>
{#if m.plan}
  {#if m.plan.estimate}<EstimateCard estimate={m.plan.estimate} />{/if}
  {#if m.plan.gpuModels?.length}
    <section class="space-y-2 rounded-md border p-3" aria-label="GPU assignment preview">
      <h3 class="font-medium">GPU assignment preview</h3>
      {#each m.plan.gpuModels as copy (copy.id)}
        <p class="text-sm">{copy.id} · {copy.uuid} · {copy.pool || "fixed GPU"} · {copy.capacityMiB ? (copy.capacityMiB / 1024).toFixed(1) + " GiB" : ""}</p>
        {#if !copy.fits}<p class="text-sm text-destructive">This copy is estimated to exceed this GPU's VRAM.</p>{/if}
      {/each}
    </section>
  {/if}
  <p>Context: {m.ctx.toLocaleString()} tokens · KV cache: {m.kv}</p>
  <pre class="min-w-0 overflow-auto rounded-md border bg-muted p-3 text-xs">{m.plan.diff}</pre>
  <p>llama-swap will back up and reload the configuration. The model loads on its first request.</p>
  {#if busy}<p>Wait for the server to be idle, then close this dialog and refresh.</p>{/if}
  <Dialog.Footer>
    <Button
      variant="outline"
      disabled={m.loading}
      onclick={() => {
        m.plan = undefined;
        m.error = "";
      }}
    >
      Edit
    </Button>
    <Button disabled={m.loading || busy} onclick={() => m.apply()}>Apply registration</Button>
  </Dialog.Footer>
{:else}
  <form
    class="grid min-w-0 gap-4"
    onsubmit={(e) => {
      e.preventDefault();
      m.preview();
    }}
  >
    <fieldset disabled={m.loading} class="grid min-w-0 gap-4">
    <label class="grid gap-1.5">Model name<Input required minlength={2} maxlength={64} bind:value={m.name} /></label>

    {#if m.status?.gpus?.length}
      <label class="grid gap-1.5">GPU
        <select class="h-9 rounded-md border border-input bg-background px-3" bind:value={m.gpu}>
          <option value="">Default (single model)</option>
          {#each m.status.gpus as gpu (gpu.uuid)}<option value={gpu.uuid}>GPU {gpu.index} · {gpu.name} · {(gpu.vramMiB / 1024).toFixed(1)} GiB</option>{/each}
        </select>
      </label>
      {#each m.status.gpus.filter((gpu) => m.gpu === gpu.uuid) as gpu (gpu.uuid)}
        {#if Object.keys(m.status.capacityPools ?? {}).length}
          <label class="grid gap-1.5">Capacity pool for GPU {gpu.index}
            <select class="h-9 rounded-md border border-input bg-background px-3" value={m.gpuPools[gpu.uuid] ?? m.status.gpuPoolAssignments?.[gpu.uuid] ?? ""} onchange={(event) => m.gpuPools[gpu.uuid] = event.currentTarget.value}>
              <option value="">Choose a pool</option>
              {#each Object.keys(m.status.capacityPools ?? {}) as pool}<option value={pool}>{pool}</option>{/each}
            </select>
          </label>
          <label class="grid gap-1.5">Capacity pool unit if the total is ambiguous
            <select class="h-9 rounded-md border border-input bg-background px-3" value={m.gpuPoolUnits[gpu.uuid] ?? ""} onchange={(event) => m.gpuPoolUnits[gpu.uuid] = event.currentTarget.value}>
              <option value="">Infer from GPU memory</option>
              <option value="MiB">MiB</option>
              <option value="GiB">GiB</option>
            </select>
          </label>
        {/if}
      {/each}
    {/if}

    <EstimateSettings local />
    <RegistrationContext />
    {#if m.status?.allowedFlags?.includes("--reasoning")}
      <label class="grid gap-1.5">
        Reasoning
        <select class="h-9 rounded-md border border-input bg-background px-3" bind:value={m.reasoning}>
          <option value="">Default</option><option value="on">On</option><option value="off">Off</option>
        </select>
      </label>
    {/if}
    </fieldset>
    <Button type="submit" disabled={m.loading || m.invalid}>Validate and preview</Button>
  </form>
{/if}
