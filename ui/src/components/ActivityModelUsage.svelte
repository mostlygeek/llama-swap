<script lang="ts">
  import * as Card from "$lib/components/ui/card/index.js";
  import MiddleEllipsis from "./activity-table/MiddleEllipsis.svelte";

  let { models, subtitle, unit }: {
    models: { model: string; value: number }[];
    subtitle: string;
    /** What the values count, such as "tokens". */
    unit: string;
  } = $props();

  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 2 });
  const integer = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 1 });
  const palette = ["#448ce9", "#d98b3e", "#24aa93", "#8e7be8", "#d671a6", "#a3b848"];
  const otherColor = "#768499";
  const ranked = $derived(models.map((model) => ({
    id: model.model,
    label: model.model || "Unknown model",
    value: model.value,
  })).filter((model) => model.value > 0)
    .sort((a, b) => b.value - a.value || a.id.localeCompare(b.id)));
  const total = $derived(ranked.reduce((sum, model) => sum + model.value, 0));
  const shares = $derived.by(() => {
    const rankedShares = ranked.slice(0, palette.length).map((row, i) => ({ ...row, color: palette[i] }));
    const other = total - rankedShares.reduce((sum, row) => sum + row.value, 0);
    if (other > 0) rankedShares.push({ id: "", label: "Other", value: other, color: otherColor });
    return rankedShares;
  });
  const segments = $derived.by(() => {
    let position = 0;
    return Array.from({ length: palette.length + 1 }, (_, i) => {
      const row = shares[i];
      const length = row ? row.value / total * 100 : 0;
      const segment = { length, offset: -position };
      position += length;
      return segment;
    });
  });

  function shareLabel(value: number) {
    const share = value / total;
    return share < 0.001 ? "<0.1%" : percent.format(share);
  }
</script>

<Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
  <div>
    <h2 class="pb-0 text-base font-semibold">Model usage</h2>
    <p class="text-muted-foreground mt-0.5 text-sm">{subtitle}</p>
  </div>
  <div class="flex min-w-0 flex-wrap items-center justify-center gap-x-5 gap-y-4">
    <div
      role="img"
      aria-label={`Model usage donut chart, ${integer.format(total)} total ${unit}`}
      class="relative grid size-32 shrink-0 place-items-center"
    >
      <svg viewBox="0 0 128 128" class="pointer-events-none absolute inset-0 size-full" aria-hidden="true">
        <circle cx="64" cy="64" r="56" fill="none" stroke="var(--muted)" stroke-width="16" />
        <g transform="rotate(-90 64 64)">
          {#each segments as segment, i (i)}
            <circle
              class="donut-segment"
              cx="64" cy="64" r="56" pathLength="100"
              fill="none" stroke={palette[i] ?? otherColor} stroke-width="16"
              style:--dash={`${segment.length} 100`}
              style:stroke-dashoffset={segment.offset}
            />
          {/each}
        </g>
      </svg>
      <div class="flex flex-col items-center justify-center">
        <span class="text-xl font-semibold tabular-nums">{compact.format(total)}</span>
        <span class="text-muted-foreground text-[10px]">{unit}</span>
      </div>
    </div>
    {#if total > 0}
      <ul aria-label="Share by model" class="divide-border min-w-0 flex-1 basis-40 divide-y">
        {#each shares as row, i (i)}
          <li class="grid grid-cols-[0.5rem_minmax(0,1fr)_auto] items-baseline gap-x-2 py-1 text-xs">
            <span class="size-2 rounded-[2px]" style:background-color={row.color} aria-hidden="true"></span>
            <MiddleEllipsis value={row.label} tailLength={7} />
            <span class="text-muted-foreground text-right tabular-nums">{shareLabel(row.value)}</span>
            <span class="text-muted-foreground col-start-2 text-[10px] tabular-nums" title={`${integer.format(row.value)} ${unit}`}>{compact.format(row.value)} {unit}</span>
          </li>
        {/each}
      </ul>
    {:else}
      <p class="text-muted-foreground flex-1 basis-40 text-sm">No {unit} were reported in this window.</p>
    {/if}
  </div>
</Card.Root>

<style>
  .donut-segment {
    stroke-dasharray: var(--dash);
  }

  @media (prefers-reduced-motion: no-preference) {
    .donut-segment {
      transition: stroke-dasharray 280ms ease-out, stroke-dashoffset 280ms ease-out;
    }
    @starting-style {
      .donut-segment {
        stroke-dasharray: 0 100;
      }
    }
  }
</style>
