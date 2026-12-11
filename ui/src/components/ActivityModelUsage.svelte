<script lang="ts">
  import type { ActivityOverview } from "../lib/types";
  import * as Card from "$lib/components/ui/card/index.js";
  import MiddleEllipsis from "./activity-table/MiddleEllipsis.svelte";

  let { models }: { models: ActivityOverview["models"] } = $props();

  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 2 });
  const integer = new Intl.NumberFormat();
  const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 1 });
  const palette = ["#448ce9", "#d98b3e", "#24aa93", "#8e7be8", "#d671a6", "#a3b848"];
  const ranked = $derived(models.map((model) => ({
    id: model.model,
    label: model.model || "Unknown model",
    tokens: model.input_tokens + model.output_tokens,
  })).filter((model) => model.tokens > 0)
    .sort((a, b) => b.tokens - a.tokens || a.id.localeCompare(b.id)));
  const total = $derived(ranked.reduce((sum, model) => sum + model.tokens, 0));
  const shares = $derived.by(() => {
    const rankedShares = ranked.slice(0, palette.length).map((row, i) => ({ ...row, color: palette[i] }));
    const other = total - rankedShares.reduce((sum, row) => sum + row.tokens, 0);
    if (other > 0) rankedShares.push({ id: "", label: "Other", tokens: other, color: "#768499" });
    return rankedShares;
  });
  const gradient = $derived.by(() => {
    let used = 0;
    return `conic-gradient(${shares.map((row, i) => {
      const start = used / total * 100;
      used += row.tokens;
      const end = i === shares.length - 1 ? 100 : used / total * 100;
      return `${row.color} ${start}% ${end}%`;
    }).join(", ")})`;
  });

  function shareLabel(tokens: number) {
    const share = tokens / total;
    return share < 0.001 ? "<0.1%" : percent.format(share);
  }
</script>

<Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
  <div>
    <h2 class="pb-0 text-base font-semibold">Model usage</h2>
    <p class="text-muted-foreground mt-0.5 text-sm">Share of input and output tokens</p>
  </div>
  {#if total > 0}
    <div class="flex min-w-0 flex-wrap items-center justify-center gap-x-5 gap-y-4">
      <div
        role="img"
        aria-label={`Model usage donut chart, ${integer.format(total)} total tokens`}
        class="relative grid size-32 shrink-0 place-items-center rounded-full"
        style:background-image={gradient}
      >
        <div class="bg-card flex size-24 flex-col items-center justify-center rounded-full">
          <span class="text-xl font-semibold tabular-nums">{compact.format(total)}</span>
          <span class="text-muted-foreground text-[10px]">tokens</span>
        </div>
      </div>
      <ul aria-label="Token share by model" class="divide-border min-w-0 flex-1 basis-40 divide-y">
        {#each shares as row, i (i)}
          <li class="grid grid-cols-[0.5rem_minmax(0,1fr)_auto] items-baseline gap-x-2 py-1 text-xs">
            <span class="size-2 rounded-[2px]" style:background-color={row.color} aria-hidden="true"></span>
            <MiddleEllipsis value={row.label} tailLength={7} />
            <span class="text-muted-foreground text-right tabular-nums">{shareLabel(row.tokens)}</span>
            <span class="text-muted-foreground col-start-2 text-[10px] tabular-nums" title={`${integer.format(row.tokens)} tokens`}>{compact.format(row.tokens)} tokens</span>
          </li>
        {/each}
      </ul>
    </div>
  {:else}
    <p class="text-muted-foreground py-4 text-sm">No token usage was reported in this window.</p>
  {/if}
</Card.Root>
