<script lang="ts" module>
  export interface ComparisonRow {
    label: string;
    value: string;
    detail?: string;
    bars: { value: number; color: string }[];
  }
</script>

<script lang="ts">
  let { rows, maximum, scroll = false, label }: {
    rows: ComparisonRow[];
    maximum?: number;
    scroll?: boolean;
    label: string;
  } = $props();
  const scale = $derived(maximum || Math.max(1e-9, ...rows.map((row) =>
    row.bars.reduce((total, item) => total + item.value, 0)
  )));
</script>

<ul aria-label={label} class="space-y-2.5" class:max-h-52={scroll} class:overflow-y-auto={scroll} class:pr-2={scroll}>
  {#each rows as row (row.label)}
    <li class="min-w-0">
      <div class="flex items-baseline justify-between gap-3 text-xs">
        <span class="min-w-0 truncate font-medium" title={row.label}>{row.label}</span>
        <span class="text-muted-foreground shrink-0 tabular-nums">{row.value}</span>
      </div>
      <div class="bg-muted mt-1 flex h-1.5 overflow-hidden rounded-full" aria-hidden="true">
        {#each row.bars as bar}
          <span class="h-full shrink-0 motion-safe:transition-[width] motion-safe:duration-300" style:width={`${bar.value / scale * 100}%`} style:background={bar.color}></span>
        {/each}
      </div>
      {#if row.detail}
        <p class="text-muted-foreground mt-0.5 text-[11px] tabular-nums">{row.detail}</p>
      {/if}
    </li>
  {/each}
</ul>
