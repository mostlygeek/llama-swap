<script lang="ts">
  import { onMount } from "svelte";
  import { tick } from "svelte";
  import { TriangleAlert } from "@lucide/svelte";
  import { Input } from "$lib/components/ui/input";
  import { Button } from "$lib/components/ui/button";
  import type { SettingsStore } from "$lib/managerSettingsStore.svelte";
  import { useManager, type ManagerStore } from "$lib/managerStore.svelte";
  import { placement } from "$lib/modelEditor";
  import RoutingPartCard from "./RoutingPartCard.svelte";
  let { m }: { m: SettingsStore } = $props();
  // The Settings page renders this card without the Model Manager context;
  // there the suggested value is shown instead of the edit shortcut.
  const manager: ManagerStore | undefined = (() => {
    try {
      return useManager();
    } catch {
      return undefined;
    }
  })();
  onMount(() => m.startPlacementRuntimePolling());
  const modes = [
    { value: "group", label: "Groups", help: "The groups decide which models unload each other." },
    { value: "capacity", label: "Capacity", help: "Models stay loaded together while their memory fits." },
  ];
  async function revealCapacity(event: Event) {
    const input = event.currentTarget as HTMLInputElement;
    if (input.value !== "capacity") return;
    await tick();
    // Only scroll the settings pane. Scrolling its ancestors can hide the app header.
    const pane = input.closest("main");
    const card = input.closest("section");
    if (pane && card) pane.scrollBy({ top: card.getBoundingClientRect().top - pane.getBoundingClientRect().top - 12 });
  }
  const mib = (n: number) => n.toLocaleString() + " MiB";
  const declarationMismatch = (declared: number | undefined, estimate: number) =>
    declared != null && estimate > 0 && Math.abs(declared - estimate) / estimate > 0.15;
  const from = (r: { estimated: boolean; estimate: string; fallback: boolean; vram: number }, pool: number) =>
    r.estimated ? "Estimate · " + r.estimate : r.fallback && r.vram === pool ? "Whole pool reserved" : "Manual reservation";
</script>

<RoutingPartCard
  {m}
  part="router"
  title="Router"
  confirm="The router choice is written to the config."
  wide
>
  {#if m.routingDraft}
    {@const d = m.routingDraft}
    <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
      <div class="inline-flex rounded-md border p-0.5" role="radiogroup" aria-label="Router">
        {#each modes as mode (mode.value)}
          <label
            class="relative cursor-pointer rounded has-[:focus-visible]:ring-2 has-[:focus-visible]:ring-ring px-3 py-1 text-xs has-[:checked]:bg-primary has-[:checked]:text-primary-foreground"
            title={mode.help}
          >
            <input
              class="sr-only"
              type="radio"
              name="manager-router"
              value={mode.value}
              bind:group={d.use}
              onchange={revealCapacity}
            />{mode.value === "capacity" && d.placement ? "Automatic (Fulcro)" : mode.label}
          </label>
        {/each}
      </div>
      <p class="text-xs text-muted-foreground">{modes.find((x) => x.value === d.use)?.help}</p>
    </div>
    {#if d.use === "capacity"}
      {#if d.placement}
        <section class="space-y-3 rounded-md border p-3" aria-label="Automatic Fulcro GPU placement">
          <h5 class="font-medium">Automatic (Fulcro)</h5>
          <p class="text-xs text-muted-foreground">Capacity is per GPU: a complete model must fit on one card. The combined total is not available to one model.</p>
          <div class="grid gap-2 sm:grid-cols-2">
            {#each d.placement.gpus as budget (budget.uuid)}
              {@const detected = d.detectedGPUs.find((gpu) => gpu.uuid === budget.uuid)}
              {@const actual = m.placementRuntime?.gpus?.find((gpu) => gpu.uuid === budget.uuid)}
              {@const externalMiB = actual?.externalBytes != null ? Math.ceil(actual.externalBytes / 1048576) : budget.externalMiB}
              {@const loaded = d.placementRuntime?.instances?.filter((instance) => instance.gpus.includes(budget.uuid)) ?? []}
              <div class="rounded border p-2 text-xs" title={budget.uuid}>
                <strong>GPU{detected?.index ?? "?"} · {detected?.name ?? budget.uuid}</strong>
                <p>Capacity {budget.capacityAuto ? `auto (driver: ${mib(budget.capacityMiB)})` : mib(budget.capacityMiB)} · margin {mib(budget.marginMiB)} · external {mib(externalMiB)}</p>
                <p>Usable {mib(Math.max(0, budget.capacityMiB - budget.marginMiB - externalMiB))}</p>
                <p>Measured use: {actual?.usedBytes != null ? mib(Math.ceil(actual.usedBytes / 1048576)) : "Unavailable"}</p>
                {#if actual?.unavailableReason}<p role="status" class="text-destructive">Unavailable: {actual.unavailableReason}</p>{/if}
                {#if actual?.memoryFresh === false && actual.unavailableReason}<p role="status" class="text-destructive">Driver memory sample is stale or unavailable; new loads are blocked.</p>{/if}
                <p class="text-muted-foreground">Loaded models: {loaded.length ? loaded.map((instance) => instance.model).join(", ") : "None reported"}</p>
              </div>
            {/each}
          </div>
          {#if m.placementRuntimeError}<p role="status" class="text-destructive">Could not refresh runtime GPU status: {m.placementRuntimeError}</p>{/if}
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="text-muted-foreground"><tr><th class="py-1">Model</th><th>singleMiB</th><th>Estimate</th></tr></thead>
              <tbody class="divide-y">
                {#each d.rows as row (row.id)}
                  <tr>
                    <td class="py-2 font-mono">{row.id}
                      {#if row.estimated && declarationMismatch(row.placementSingleMiB, row.vram)}
                        <div role="status" class="mt-1 max-w-lg whitespace-normal rounded border border-amber-500/40 bg-amber-500/5 p-2 font-sans text-amber-800 dark:text-amber-200">
                          Declared memory differs from the estimate by more than 15%.
                          {#if row.suggestedSingleMiB}{#if manager}{@const mm = manager}<Button class="mt-1" size="sm" variant="outline" disabled={mm.loading} onclick={async () => { await mm.edit(row.id); if (mm.editor) mm.editor.values[placement.single] = String(row.suggestedSingleMiB); }}>Use suggested value ({mib(row.suggestedSingleMiB)})</Button>{:else}<p class="mt-1 text-xs text-muted-foreground">Suggested: {mib(row.suggestedSingleMiB)}</p>{/if}{/if}
                        </div>
                      {/if}
                    </td>
                    <td>{row.placementSingleMiB ? mib(row.placementSingleMiB) : "Not set"}</td>
                    <td>{row.estimated ? mib(row.vram) : "Unavailable"}</td>
                  </tr>
                {:else}<tr><td colspan="4" class="py-2 text-muted-foreground">No models configured.</td></tr>{/each}
              </tbody>
            </table>
          </div>
        </section>
      {:else}
      <div role="note" class="space-y-1.5 rounded-md border border-amber-500/40 bg-amber-500/5 p-3 text-xs">
        <p class="flex items-center gap-1.5 font-medium"><TriangleAlert class="size-4 text-amber-500" />What changes</p>
        <ul class="list-disc space-y-1 pl-5 text-muted-foreground">
          <li>Groups stop applying. A model unloads when another one needs its memory, or after its idle time.</li>
          <li>llama-swap does not measure memory: it uses the sizes below. If one is too low, the second model fails to start.</li>
          <li>A request that needs memory waits until the models it unloads finish their requests.</li>
          <li>After a config reload, the old and new processes overlap for a moment.</li>
        </ul>
      </div>
      <p class="text-xs">
        GPU: <strong>{mib(d.pools.vram)}</strong>{#if d.usesRam}, RAM: <strong>{mib(d.pools.ram)}</strong>{/if}
        <span class="text-muted-foreground">(Settings → Model Manager limits)</span>
      </p>
      <p class="text-xs text-muted-foreground">
        Capacity reserves memory for scheduling. Runtime memory stays in RAM even with GPU offload.
        A full GPU reservation isolates models without a GGUF estimate. A dash means RAM use is unknown.
      </p>
      <div class="@container overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead class="text-muted-foreground">
            <tr>
              <th class="py-1 font-normal">Model</th>
              <th class="px-2 font-normal">VRAM</th>
              {#if d.usesRam}<th class="px-2 font-normal">RAM</th>{/if}
              <th class="hidden px-2 font-normal @lg:table-cell">From</th>
            </tr>
          </thead>
          <tbody class="divide-y">
            {#each d.rows as row (row.id)}
              <tr>
                <td class="py-2 wrap-anywhere">
                  <span class="font-mono">{row.id}</span>
                  {#if row.files?.length}
                    <details class="mt-1 text-muted-foreground">
                      <summary class="cursor-pointer">Model asset set · {mib(row.assetBytes ?? 0)}</summary>
                      <ul class="mt-1 space-y-1">{#each row.files as file (file)}<li class="break-all font-mono">{file}</li>{/each}</ul>
                      <p>Memory is manual for this model type.</p>
                    </details>
                  {/if}
                  {#if row.lazyMiB}
                    <div class="text-muted-foreground">{mib(row.lazyMiB)} on demand from disk</div>
                  {/if}
                  {#if row.suggestion}
                    <details class="mt-1 text-muted-foreground">
                      <summary class="cursor-pointer">GPU first preview</summary>
                      <p>VRAM {mib(row.suggestion.vram)} · RAM {mib(row.suggestion.ram)} · 5% reserve</p>
                      <code>{row.suggestion.flags}</code>
                      <p>Requires a launch command change. Saving the router keeps the current command.</p>
                    </details>
                  {/if}
                </td>
                <td class="px-2 tabular-nums">
                  {#if row.estimated}{mib(row.vram)}{:else}
                    <Input
                      class="h-7 w-20 text-xs @lg:w-28"
                      type="number"
                      min="0"
                      step="1"
                      aria-label={"VRAM MiB for " + row.id}
                      bind:value={row.vram}
                    />
                  {/if}
                </td>
                {#if d.usesRam}<td class="px-2 tabular-nums">
                  {row.estimated || row.ram ? mib(row.ram) : "—"}
                  {#if row.estimated}
                    <span class="hidden text-muted-foreground @xl:block">{mib(row.cpuMiB)} CPU weights + KV</span>
                  {/if}
                </td>{/if}
                <td class="hidden px-2 whitespace-nowrap text-muted-foreground @lg:table-cell" title={row.estimate}>{from(row, d.pools.vram)}</td>
              </tr>
            {:else}
              <tr><td class="py-3 text-muted-foreground" colspan={d.usesRam ? 4 : 3}>No models configured.</td></tr>
            {/each}
          </tbody>
        </table>
      </div>
      {/if}
    {/if}
  {/if}
</RoutingPartCard>
