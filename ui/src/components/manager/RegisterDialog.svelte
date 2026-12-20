<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import EstimateCard from "./EstimateCard.svelte";
  import EstimateSettings from "./EstimateSettings.svelte";
  const m = useManager();
  let busy = $derived(!!m.status?.running?.length || !!m.running.length);
  $effect(() => {
    if (m.action === "register" && m.contextAutomatic && m.registration && m.tpl) {
      m.template; m.kv; m.projector; m.policy; m.reserve; m.gpu;
      void m.calculateContext();
    }
  });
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
    <label class="grid gap-1.5">Additional names (comma-separated)<Input bind:value={m.aliases} placeholder="model-no-thinking" /></label>
    <p class="-mt-3 text-xs text-muted-foreground">All names use one server process. Clients can keep requesting their existing name.</p>
    {#if m.aliases.trim()}
      <label class="grid gap-1.5">Names with reasoning off<Input bind:value={m.reasoningOffAliases} placeholder="model-no-thinking" /></label>
      <p class="-mt-3 text-xs text-muted-foreground">These names set chat_template_kwargs.enable_thinking to false for that request.</p>
    {/if}

    {#if m.status?.placementActive}
      <div class="grid gap-1.5">
        <strong>GPU</strong>
        <span>Automatic (Fulcro) · one shared registration across the configured GPUs.</span>
      </div>
    {:else if m.status?.gpus?.length}
      <label class="grid gap-1.5">GPU
        <select class="h-9 rounded-md border border-input bg-background px-3" bind:value={m.gpu}>
          <option value="">Default (single model)</option>
          {#each m.status.gpus as gpu (gpu.uuid)}<option value={gpu.uuid}>GPU {gpu.index} · {gpu.name} · {(gpu.vramMiB / 1024).toFixed(1)} GiB</option>{/each}
        </select>
      </label>
      {#each m.status.gpus.filter((gpu) => m.gpu === gpu.uuid) as gpu (gpu.uuid)}
        {#if Object.keys(m.status.capacityPools ?? {}).length > 1 && !m.status.gpuPoolAssignments?.[gpu.uuid]}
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

    <section class="grid gap-2 rounded-md border p-3" aria-label="Automatic context">
      <div class="flex items-center justify-between gap-2">
        <label for="registration-context" class="font-medium">Context</label>
        <Button type="button" size="sm" variant="outline" onclick={() => {
          if (m.contextAutomatic) {
            m.contextAutomatic = false;
            if (m.ctx < 512) m.ctx = m.tpl?.defaultCtx ?? 8192;
          } else {
            m.contextAutomatic = true;
            m.ctx = 0;
            void m.calculateContext();
          }
        }}>
          {m.contextAutomatic ? "Set manually" : "Calculate automatically"}
        </Button>
      </div>
      {#if m.contextAutomatic}
        <p aria-live="polite">Automatic · {m.autoContextPending ? "calculating…" : m.ctx ? m.ctx.toLocaleString() : "calculating…"} tokens
          {#if m.contextPerSlot > 0 && m.contextPerSlot !== m.ctx} · {m.contextPerSlot.toLocaleString()} per request × {m.contextSequences}{/if}
        </p>
        {#if m.contextEstimate}
          <p>{m.contextEstimate.fit === "no" ? "Does not fit on one GPU" : m.contextEstimate.fit === "tight" ? "Fits with little headroom" : "Fits on one GPU"} · {m.contextEstimate.vramGiB.toFixed(1)} GiB VRAM</p>
        {/if}
        {#if m.contextError}<p role="alert" class="text-destructive">{m.contextError}</p>{/if}
      {:else}
        <Input id="registration-context" type="number" min="512" max={m.tpl?.maxCtx} bind:value={m.ctx} />
      {/if}
    </section>
    <details class="rounded-md border p-3">
      <summary class="cursor-pointer font-medium">Advanced settings</summary>
      <div class="mt-3 grid gap-4">
        <EstimateSettings local />
        {#if m.modelInfo?.repo}<p class="text-xs">Model source: {m.modelInfo.repo}</p>{/if}
        {#if m.modelInfo?.reasoning}
          <label class="grid gap-1.5">
            Reasoning
            <select class="h-9 rounded-md border border-input bg-background px-3" bind:value={m.reasoning}>
              <option value="">Use template default</option><option value="on">On</option><option value="off">Off</option>
            </select>
            <span>Template default: {m.modelInfo.reasoningDefault}. Choose On or Off to override it.</span>
          </label>
        {/if}
      </div>
    </details>
    </fieldset>
    <Button type="submit" disabled={m.loading || m.invalid}>Validate and preview</Button>
  </form>
{/if}
