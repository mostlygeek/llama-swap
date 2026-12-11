<script lang="ts" module>
  export interface ModelDot {
    model: string;
    first: number;
    second?: number;
    detail: string;
  }
</script>

<script lang="ts">
  let { rows, label, valueLabel, maximum, format, colors }: {
    rows: ModelDot[];
    label: string;
    valueLabel: string;
    maximum: number;
    format: (value: number) => string;
    colors: readonly string[];
  } = $props();
  const ticks = $derived([0, maximum / 2, maximum]);
  const position = (value: number) => `${value / maximum * 100}%`;
</script>

<div class="border-border border-t pt-2" style:--model-dot-readout={colors.length > 1 ? "6.5rem" : "3.5rem"}>
  <div class="model-dot-row grid items-center gap-3 pb-1 text-[10px] text-muted-foreground">
    <span>Model</span>
    <div class="flex justify-between tabular-nums" aria-hidden="true">
      {#each ticks as tick (tick)}<span>{format(tick)}</span>{/each}
    </div>
    <span class="text-right">{valueLabel}</span>
  </div>
  <ol aria-label={label} class="divide-border max-h-52 divide-y overflow-y-auto">
    {#each rows as row (row.model)}
      <li class="model-dot-row grid items-center gap-3 py-1.5 text-xs">
        <div class="min-w-0">
          <div class="truncate font-medium" title={row.model}>{row.model}</div>
          <div class="text-muted-foreground text-[10px] tabular-nums">{row.detail}</div>
        </div>
        <div class="relative flex h-5 items-center" aria-hidden="true">
          {#each ticks as tick (tick)}
            <span class="border-border absolute inset-y-0 border-l" style:left={position(tick)}></span>
          {/each}
          {#if row.second !== undefined}
            <span class="absolute h-0.5 rounded bg-muted-foreground/50 motion-safe:transition-[left,width] motion-safe:duration-300"
              style:left={position(row.first)} style:width={position(row.second - row.first)}></span>
            <span class="border-card absolute size-2.5 -translate-x-1/2 rounded-full border motion-safe:transition-[left] motion-safe:duration-300"
              style:left={position(row.second)} style:background-color={colors[1]}></span>
          {/if}
          <span class="border-card absolute size-2.5 -translate-x-1/2 rounded-full border motion-safe:transition-[left] motion-safe:duration-300"
            style:left={position(row.first)} style:background-color={colors[0]}></span>
        </div>
        <span class="text-muted-foreground whitespace-nowrap text-right tabular-nums">
          {format(row.first)}{row.second !== undefined ? ` / ${format(row.second)}` : ""}
        </span>
      </li>
    {/each}
  </ol>
</div>

<style>
  .model-dot-row {
    grid-template-columns: minmax(0, 1.15fr) minmax(2.75rem, 1fr) var(--model-dot-readout);
  }
</style>
