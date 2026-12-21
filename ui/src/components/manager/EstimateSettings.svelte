<script lang="ts">
  import { useManager } from "$lib/managerStore.svelte";
  import { bytes } from "$lib/manager";
  import { estimateFieldErrors, reserveDescription } from "$lib/estimateSettings";
  const m = useManager();
  let { local = false }: { local?: boolean } = $props();
  let projector = $derived(local ? m.projector : m.mmproj);
  let fieldErrors = $derived(m.tpl ? estimateFieldErrors(m.tpl, m.ctx, m.kv, m.policy, m.reserve) : []);
</script>

<div class={["grid gap-4 sm:grid-cols-2", !local && "xl:grid-cols-4"]}>
  <label>
    Template
    <select value={m.template} onchange={(e) => m.defaults(e.currentTarget.value)}>
      {#each m.templates as t}<option value={t.name}>{t.name}{m.status?.routerUse === "capacity" ? "" : " · " + t.group}</option>{/each}
    </select>
    <span>Sets how llama-server starts. Flags such as -ngl, -ot and --load-mode decide GPU and CPU placement.</span>
  </label>
  <label>
    Context
    <input type="number" min="512" max={m.tpl?.maxCtx} required bind:value={m.ctx} />
    <span>History, prompt and reply share this budget.
      {#if m.tpl}Template default: {m.tpl.defaultCtx.toLocaleString()} · Range: 512–{m.tpl.maxCtx.toLocaleString()}.{/if}</span>
  </label>
  <label>
    KV cache
    <select bind:value={m.kv}>
      {#each m.tpl?.kvTypes ?? [] as k}<option>{k}</option>{/each}
    </select>
    <span>Cache precision. q8_0 uses about half the memory of f16.</span>
  </label>
  {#if local ? m.localProjectors.length > 0 : !!m.repo?.quants?.some((q) => q.mmproj)}
  <label>
    Vision projector
    <select
      value={projector}
      onchange={(e) => {
        if (local) m.projector = e.currentTarget.value;
        else m.mmproj = e.currentTarget.value;
      }}
    >
      <option value="">None</option>
      {#if local}
        {#each m.localProjectors as file}<option value={file}>{file}</option>{/each}
      {:else}
        {#each m.repo?.quants?.filter((q) => q.mmproj) ?? [] as q}<option value={q.name}>
            {q.name} · {bytes(q.size)}
          </option>{/each}
      {/if}
    </select>
    <span>Optional mmproj file for image input.</span>
  </label>
  {/if}
  <label>
    Input tensor placement
    <select bind:value={m.policy}>
      <option value="gpu">GPU first</option>
      <option value="balanced">Balanced</option>
      <option value="manual">Manual · template only</option>
    </select>
    <span>Move compatible input tables when they fit. Existing overrides and on-demand reads stay intact.</span>
  </label>
  {#if m.policy !== "manual"}
    <label>
      VRAM reserve (%)
      <input type="number" min="0" max="100" step="1" required bind:value={m.reserve} />
      <span>{reserveDescription(m.policy, m.reserve)}</span>
    </label>
  {/if}
</div>
{#if !m.tpl}<p role="alert">Configure a template to enable estimates and registration.</p>
{:else}
  {#each fieldErrors as error}<p role="alert">{error}</p>{/each}
{/if}

<style>
  label {
    display: grid;
    align-content: start;
    min-width: 0;
    gap: 0.375rem;
    font-weight: 500;
  }
  span {
    color: var(--muted-foreground);
    font-size: 0.75rem;
    font-weight: 400;
  }
  input,
  select {
    min-width: 0;
    height: 2.25rem;
    border: 1px solid var(--input);
    background: var(--background);
    border-radius: 0.375rem;
    padding-inline: 0.75rem;
  }
</style>
