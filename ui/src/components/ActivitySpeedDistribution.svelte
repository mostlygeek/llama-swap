<script lang="ts">
  import type { ActivityDiagnostics } from "../lib/types";
  import { niceMax } from "../lib/perfData";

  let { sizes, mode, color }: {
    sizes: ActivityDiagnostics["prompt_sizes"];
    mode: "prefill" | "decode";
    color: string;
  } = $props();

  const integer = new Intl.NumberFormat();
  const detail = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const peak = $derived(niceMax(Math.max(...sizes.map((size) => size[mode].p90))));
  const ticks = $derived([0, peak / 4, peak / 2, 3 * peak / 4, peak]);
  const position = (value: number) => `${100 * value / peak}%`;
</script>

<div class="text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-xs">
  <span class="inline-flex items-center gap-1.5">
    <span class="size-2 rounded-full" style:background-color={color}></span> Median
  </span>
  <span class="inline-flex items-center gap-1.5">
    <span class="h-0.5 w-4" style:background-color={color}></span> p10–p90
  </span>
</div>

<div class="grid grid-cols-[5.5rem_minmax(0,1fr)_3.25rem] items-center gap-x-2 gap-y-1 text-xs sm:grid-cols-[7.75rem_minmax(0,1fr)_4.5rem] sm:gap-x-3">
  <div class="text-muted-foreground text-[10px]">Uncached tokens</div>
  <div class="text-muted-foreground flex justify-between text-[10px] tabular-nums" aria-hidden="true">
    {#each ticks as tick (tick)}<span>{compact.format(tick)}</span>{/each}
  </div>
  <div class="text-muted-foreground text-right text-[10px]">Samples</div>

  {#each sizes as size, index (size.min_tokens)}
    {@const next = sizes[index + 1]?.min_tokens}
    {@const range = next === undefined
      ? `${integer.format(size.min_tokens)}+`
      : `${integer.format(size.min_tokens)}–${integer.format(next - 1)}`}
    {@const speed = size[mode]}
    <div class="font-medium tabular-nums">{range}</div>
    <div
      class="bg-muted/35 relative flex h-8 items-center rounded-md"
      role="img"
      aria-label={speed.samples ? `${range} uncached tokens. p10 ${detail.format(speed.p10)}, median ${detail.format(speed.p50)}, p90 ${detail.format(speed.p90)} tokens per second. ${integer.format(speed.samples)} samples.` : `${range} uncached tokens. No data.`}
      title={speed.samples ? `p10: ${detail.format(speed.p10)} · Median: ${detail.format(speed.p50)} · p90: ${detail.format(speed.p90)} tok/s` : undefined}
    >
      {#each ticks as tick (tick)}
        <span aria-hidden="true" class="border-border/75 absolute inset-y-0 border-l" style:left={position(tick)}></span>
      {/each}
      {#if speed.samples}
        <span class="absolute h-0.5 opacity-70 motion-safe:transition-[left,width] motion-safe:duration-300" style:left={position(speed.p10)} style:width={position(speed.p90 - speed.p10)} style:background-color={color}></span>
        <span class="absolute h-2 w-px opacity-70 motion-safe:transition-[left] motion-safe:duration-300" style:left={position(speed.p10)} style:background-color={color}></span>
        <span class="absolute h-2 w-px opacity-70 motion-safe:transition-[left] motion-safe:duration-300" style:left={position(speed.p90)} style:background-color={color}></span>
        <span class="border-card absolute size-2.5 -translate-x-1/2 rounded-full border motion-safe:transition-[left] motion-safe:duration-300" style:left={position(speed.p50)} style:background-color={color}></span>
      {:else}
        <span aria-hidden="true" class="text-muted-foreground px-2 text-[10px]">No data</span>
      {/if}
    </div>
    <div class="text-muted-foreground text-right tabular-nums">{integer.format(speed.samples)}</div>
  {/each}
  <div class="text-muted-foreground col-start-2 text-center text-[10px]">Tokens/sec</div>
</div>
