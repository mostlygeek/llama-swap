<script lang="ts" module>
  export interface TimelineSeries {
    label: string;
    color: string;
    values: (number | null)[];
  }

  /** A percentage line drawn over the bars against its own 0–100% axis on the right. */
  export interface TimelineOverlay {
    label: string;
    color: string;
    values: (number | null)[];
  }
</script>

<script lang="ts">
  import { SvelteSet } from "svelte/reactivity";
  import { niceMax } from "../lib/perfData";
  import { formatActivityRange } from "../lib/activityTime";

  interface Props {
    label: string;
    starts: number[];
    from: number;
    to: number;
    interval: number;
    series: TimelineSeries[];
    height?: number;
    maximum?: number;
    format?: (value: number) => string;
    notes?: string[];
    emptyMessage?: string;
    trend?: "line" | "band";
    overlay?: TimelineOverlay;
    /** Draws a gap between stacked bars, for series whose colors are hard to tell apart. */
    gaps?: boolean;
  }

  let { label, starts, from, to, interval, series, height = 158, maximum, format, notes, emptyMessage, trend, overlay, gaps = false }: Props = $props();
  let active = $state<number | null>(null);
  let keyboardIndex = $state(0);
  let bucketSlots = $state(0);
  const cursor = $derived(Math.min(keyboardIndex, starts.length - 1));
  const slots = $derived(Array.from({ length: bucketSlots }, (_, i) => i));

  $effect(() => {
    // Keep surplus slots alive so their bars can shrink when the window changes.
    bucketSlots = Math.max(bucketSlots, starts.length);
  });
  // Stacked bars and line trends can hide a series; the band trend reads
  // its two series by position, so it keeps a static legend.
  const toggleable = $derived(trend !== "band" && (series.length > 1 || overlay !== undefined));
  const hidden = new SvelteSet<string>();
  const visibleSeries = $derived(toggleable ? series.filter((item) => !hidden.has(item.label)) : series);
  const showOverlay = $derived(overlay !== undefined && !hidden.has(overlay.label));
  const visibleCount = $derived(visibleSeries.length + (showOverlay ? 1 : 0));
  $effect(() => {
    // A mode without the overlay (e.g. Tokens/sec) can inherit hidden
    // selections that left only the overlay visible; restore one series.
    if (toggleable && visibleCount === 0 && series.length) hidden.delete(series[0].label);
  });
  const peak = $derived(Math.max(...starts.map((_, i) => trend
    ? Math.max(0, ...visibleSeries.map((item) => item.values[i] ?? 0))
    : visibleSeries.reduce((sum, item) => sum + (item.values[i] ?? 0), 0))));
  const max = $derived(maximum ?? Math.ceil(niceMax(peak / 4)) * 4);
  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const number = new Intl.NumberFormat();
  const date = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
  const time = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
  const tickIndexes = $derived(Array.from({ length: 5 }, (_, i) => Math.round(i * (starts.length - 1) / 4)));

  function tickLabel(i: number) {
    const t = starts[i] * 1000;
    if (interval <= 3600) return time.format(t);
    return date.format(t);
  }

  function detail(i: number) {
    const start = Math.max(from, starts[i]);
    return formatActivityRange(start, starts[i + 1] ?? to);
  }

  const inspected = $derived(active !== null && active < starts.length ? active : null);

  function readout(value: number | null) {
    return value === null ? "No data" : (format ?? number.format)(value);
  }

  const trendX = (index: number) => 1000 * (Math.max(0, index) + 0.5) / starts.length;
  const trendY = (value: number | null | undefined) => 100 - 100 * (value ?? 0) / max;

  const percent = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
  const overlayReadout = (value: number | null | undefined) => value == null ? "No data" : `${percent.format(value)}%`;
  const overlayPath = $derived.by(() => {
    if (!overlay) return "";
    // Empty buckets have no rate, so the line bridges them rather than breaking into dots.
    let path = "";
    overlay.values.forEach((value, i) => {
      if (value == null) return;
      path += `${path ? "L" : "M"}${trendX(i)},${100 - value}`;
    });
    return path;
  });

  const trendSegments = $derived(slots.map((offset) => {
    const index = starts.length - 1 - offset;
    const x = trendX(index);
    const previousX = trendX(index - 1);
    const points = visibleSeries.map((item) => {
      const current = item.values[index];
      const previous = item.values[index - 1];
      return {
        y: trendY(current),
        previousY: trendY(previous),
        visible: index >= 0 && current != null,
        joinsPrevious: index > 0 && current != null && previous != null,
      };
    });
    return { x, previousX, points };
  }));
</script>

<div>
  {#if series.length > 1 || overlay}
  <div class="text-muted-foreground mb-4 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs">
    {#each [...series, ...(overlay ? [overlay] : [])] as item (item.label)}
      {@const line = item === overlay || trend === "line"}
      {#if toggleable}
        {@const shown = !hidden.has(item.label)}
        <button
          type="button"
          class="hover:text-foreground focus-visible:ring-ring/50 inline-flex cursor-pointer items-center gap-1.5 rounded-sm whitespace-nowrap outline-none focus-visible:ring-[3px] disabled:cursor-default disabled:hover:text-inherit"
          aria-pressed={shown}
          disabled={shown && visibleCount === 1}
          onclick={() => shown ? hidden.add(item.label) : hidden.delete(item.label)}
        >
          <span class={line ? "h-0.5 w-3 rounded-full" : "size-2 rounded-[2px]"} class:opacity-40={!shown} style:background={item.color}></span>
          <span class:line-through={!shown}>{item.label}</span>
          {#if item === overlay}<span class="sr-only">(right axis)</span>{/if}
        </button>
      {:else}
        <span class="inline-flex items-center gap-1.5 whitespace-nowrap">
          <span class="size-2 rounded-[2px]" style:background={item.color}></span>{item.label}
        </span>
      {/if}
    {/each}
  </div>
  {/if}

  <div class="grid gap-x-2 {overlay ? 'grid-cols-[2.65rem_minmax(0,1fr)_2rem]' : 'grid-cols-[2.65rem_minmax(0,1fr)]'}">
    <div class="text-muted-foreground -my-1.5 flex flex-col justify-between text-right text-[10px] tabular-nums" class:invisible={visibleSeries.length === 0} aria-hidden="true">
      {#each [max, max * 0.75, max * 0.5, max * 0.25, 0] as value}
        <span>{(format ?? compact.format)(value)}</span>
      {/each}
    </div>
    <div class="relative border-b outline-none focus-within:ring-2 focus-within:ring-ring" style:height={`${height}px`}>
      <input
        class="sr-only"
        type="range"
        min="0"
        max={starts.length - 1}
        value={cursor}
        aria-label={label}
        aria-valuetext={[`${detail(cursor)}.`, ...visibleSeries.map((item) => `${item.label}: ${readout(item.values[cursor])}`), showOverlay && `${overlay?.label}: ${overlayReadout(overlay?.values[cursor])}`, notes?.[cursor]].filter(Boolean).join(" ")}
        onfocus={() => active = cursor}
        onblur={() => active = null}
        oninput={(event) => {
          keyboardIndex = event.currentTarget.valueAsNumber;
          active = keyboardIndex;
        }}
      />
      <div class="pointer-events-none absolute inset-0 flex flex-col justify-between" aria-hidden="true">
        {#each [1, 2, 3, 4, 5] as line (line)}
          <span class="border-border/65 border-t"></span>
        {/each}
      </div>
      <div
        class="relative h-full overflow-hidden"
        aria-hidden="true"
        onpointermove={(event) => {
          const bounds = event.currentTarget.getBoundingClientRect();
          active = Math.max(0, Math.min(starts.length - 1, Math.floor((event.clientX - bounds.left) / bounds.width * starts.length)));
        }}
        onpointerleave={() => active = null}
      >
        {#if trend}
          <svg viewBox="0 0 1000 100" preserveAspectRatio="none" class="absolute inset-0 size-full overflow-visible">
            {#if trend === "band"}
              {#each trendSegments as segment, i (i)}
                {@const [lower, upper] = segment.points}
                {@const path = `M${segment.previousX},${lower.previousY} L${segment.x},${lower.y} L${segment.x},${upper.y} L${segment.previousX},${upper.previousY} Z`}
                <path class="trend-segment" d={path} style:--trend-path={`path("${path}")`}
                  fill={series[1].color} style:opacity={lower.joinsPrevious && upper.joinsPrevious ? 0.18 : 0} />
              {/each}
            {/if}
            {#each visibleSeries as item, line (item.label)}
              {#each trendSegments as segment, i (i)}
                {@const point = segment.points[line]}
                {@const path = `M${segment.previousX},${point.previousY} L${segment.x},${point.y}`}
                <path class="trend-segment" d={path} style:--trend-path={`path("${path}")`}
                  fill="none" stroke={item.color} stroke-width="1.75" vector-effect="non-scaling-stroke"
                  style:opacity={point.joinsPrevious ? 1 : 0} />
                {@const dot = `M${segment.x},${point.y} h0.01`}
                <path class="trend-segment" d={dot} style:--trend-path={`path("${dot}")`}
                  stroke={item.color} stroke-linecap="round" stroke-width="4" vector-effect="non-scaling-stroke"
                  style:opacity={point.visible ? 1 : 0} />
              {/each}
            {/each}
          </svg>
          {#if inspected !== null}
            <div class="border-muted-foreground/70 pointer-events-none absolute inset-y-0 border-l border-dashed"
              style:left={`${trendX(inspected) / 10}%`}></div>
          {/if}
        {:else}
          {#each slots as offset (offset)}
            {@const i = starts.length - 1 - offset}
            <div
              class="timeline-bucket absolute inset-y-0 flex min-w-0 flex-col-reverse overflow-hidden px-px sm:px-[2px]"
              class:bg-accent={i >= 0 && inspected === i}
              style:left={`${Math.max(0, i) / starts.length * 100}%`}
              style:width={i >= 0 ? `${100 / starts.length}%` : "0%"}
            >
              {#each series as item, s (item.label)}
                {@const value = i >= 0 && visibleSeries.includes(item) ? item.values[i] : null}
                <span
                  class="timeline-bar block"
                  class:stacked={gaps && !!value && series.slice(0, s).some((below) => below.values[i] && visibleSeries.includes(below))}
                  style:--bar-height={`${(value ?? 0) / max * 100}%`}
                  style:background={item.color}
                ></span>
              {/each}
            </div>
          {/each}
          {#if overlay}
            <svg viewBox="0 0 1000 100" preserveAspectRatio="none" class="overlay-line pointer-events-none absolute inset-0 size-full overflow-visible" style:opacity={showOverlay ? 1 : 0}>
              <path d={overlayPath} fill="none" stroke="var(--card)" stroke-width="4" stroke-linejoin="round" vector-effect="non-scaling-stroke" />
              <path d={overlayPath} fill="none" stroke={overlay.color} stroke-width="2" stroke-linejoin="round" vector-effect="non-scaling-stroke" />
              {#if overlay.values.filter((v) => v != null).length === 1}
                {@const i = overlay.values.findIndex((v) => v != null)}
                <path d={`M${trendX(i)},${100 - (overlay.values[i] ?? 0)} h0.01`} stroke={overlay.color} stroke-linecap="round" stroke-width="4" vector-effect="non-scaling-stroke" />
              {/if}
            </svg>
          {/if}
        {/if}
      </div>
      {#if emptyMessage}
        <p class="text-muted-foreground pointer-events-none absolute inset-0 grid place-items-center px-2 text-center text-xs">{emptyMessage}</p>
      {/if}
      {#if inspected !== null}
        <div
          class="border-border bg-popover text-popover-foreground pointer-events-none absolute top-2 z-10 min-w-36 rounded-lg border px-3 py-2 text-xs shadow-md"
          class:left-2={inspected > starts.length / 2}
          class:right-2={inspected <= starts.length / 2}
          aria-hidden="true"
        >
          <p class="mb-1 font-medium">{detail(inspected)}</p>
          {#each visibleSeries as item (item.label)}
            <div class="text-muted-foreground flex justify-between gap-4">
              <span>{item.label}</span><span class="text-foreground tabular-nums">{readout(item.values[inspected])}</span>
            </div>
          {/each}
          {#if overlay && showOverlay}
            <div class="text-muted-foreground flex justify-between gap-4">
              <span>{overlay.label}</span><span class="text-foreground tabular-nums">{overlayReadout(overlay.values[inspected])}</span>
            </div>
          {/if}
          {#if notes?.[inspected]}<p class="text-muted-foreground mt-1">{notes[inspected]}</p>{/if}
        </div>
      {/if}
    </div>
    {#if overlay}
      <div class="-my-1.5 flex flex-col justify-between text-[10px] tabular-nums" class:invisible={!showOverlay} style:color={overlay.color} aria-hidden="true">
        {#each [100, 75, 50, 25, 0] as value (value)}
          <span>{value}%</span>
        {/each}
      </div>
    {/if}
    <div class="text-muted-foreground col-start-2 mt-2 flex justify-between text-[10px] tabular-nums" aria-hidden="true">
      {#each tickIndexes as i, index (index)}
        <span class:hidden={index % 2 === 1} class:sm:inline={index % 2 === 1}>{tickLabel(i)}</span>
      {/each}
    </div>
  </div>
</div>

<style>
  .timeline-bar {
    height: var(--bar-height);
  }

  .timeline-bar.stacked {
    border-bottom: 1px solid var(--card);
  }

  .trend-segment {
    d: var(--trend-path);
  }

  @media (prefers-reduced-motion: no-preference) {
    .timeline-bucket {
      transition: left 280ms ease-out, width 280ms ease-out;
    }
    .timeline-bar {
      transition: height 280ms ease-out;
    }
    .trend-segment {
      transition: d 280ms ease-out, opacity 280ms ease-out;
    }
    .overlay-line {
      transition: opacity 200ms ease-out;
    }
    @starting-style {
      .timeline-bar {
        height: 0;
      }
      .trend-segment {
        opacity: 0;
      }
    }
  }
</style>
