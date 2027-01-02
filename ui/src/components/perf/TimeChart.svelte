<script lang="ts" module>
  import type { Points } from "../../lib/perfData";

  export interface ChartSeries {
    points: Points;
    /** a CSS color, e.g. var(--perf-1) */
    color: string;
    /** shade the area under the line */
    fill?: boolean;
    /** draw thinner, for a secondary series */
    thin?: boolean;
    /** fill down to this series instead of the baseline, for stacked bands */
    base?: Points;
    /** fill down (or up) to this value instead of yMin, e.g. 0 */
    fillTo?: number;
    /** opacity of the fill, default 0.14 */
    fillOpacity?: number;
  }

  export interface RefLine {
    value: number;
    label?: string;
  }

  /** A tick label on one y axis edge. `at` is a value in the plot's y space. */
  export interface AxisTick {
    at: number;
    label: string;
  }
</script>

<script lang="ts">
  import { hoverTime } from "./hover";
  import { gapOf, valueAt } from "../../lib/perfData";

  interface Props {
    series: ChartSeries[];
    /** x domain, unix ms */
    from: number;
    to: number;
    yMin?: number;
    yMax: number;
    height?: number;
    /** points further apart than this, or 2.5 of a series' own interval if
     * larger, are not joined */
    maxGap: number;
    refs?: RefLine[];
    label?: string;
    /** tick labels on the left y edge, e.g. percent */
    leftTicks?: AxisTick[];
    /** tick labels on the right y edge, e.g. raw MB/s on the same scale */
    rightTicks?: AxisTick[];
  }

  let {
    series,
    from,
    to,
    yMin = 0,
    yMax,
    height = 40,
    maxGap,
    refs = [],
    label = "",
    leftTicks = [],
    rightTicks = [],
  }: Props = $props();

  let width = $state(0);
  const pad = 2; // room for the stroke at the top and bottom

  const x = (t: number) => ((t - from) / (to - from)) * width;
  const y = (v: number) => {
    const span = yMax - yMin || 1;
    const f = Math.min(1, Math.max(0, (v - yMin) / span));
    return pad + (1 - f) * (height - 2 * pad);
  };

  /** Splits points into runs without large gaps. */
  function runs(p: Points): [number, number][] {
    const out: [number, number][] = [];
    const gap = gapOf(p, maxGap);
    let start = 0;
    for (let i = 1; i <= p.t.length; i++) {
      if (i === p.t.length || p.t[i] - p.t[i - 1] > gap) {
        out.push([start, i]);
        start = i;
      }
    }
    return out;
  }

  function linePath(p: Points): string {
    let d = "";
    for (const [a, b] of runs(p)) {
      for (let i = a; i < b; i++) {
        d += `${i === a ? "M" : "L"}${x(p.t[i]).toFixed(1)},${y(p.v[i]).toFixed(1)}`;
      }
    }
    return d;
  }

  function areaPath(p: Points, under?: Points, fillTo?: number): string {
    let d = "";
    const floor = (i: number) => {
      if (!under) return fillTo ?? yMin;
      if (under.t[i] === p.t[i]) return under.v[i];
      return valueAt(under, p.t[i], gapOf(under, maxGap)) ?? yMin;
    };
    for (const [a, b] of runs(p)) {
      if (b - a < 2) continue;
      for (let i = a; i < b; i++) d += `${i === a ? "M" : "L"}${x(p.t[i]).toFixed(1)},${y(p.v[i]).toFixed(1)}`;
      for (let i = b - 1; i >= a; i--) d += `L${x(p.t[i]).toFixed(1)},${y(floor(i)).toFixed(1)}`;
      d += "Z";
    }
    return d;
  }

  const paths = $derived(
    width > 0
      ? series.map((s) => ({ s, line: linePath(s.points), area: s.fill ? areaPath(s.points, s.base, s.fillTo) : "" }))
      : [],
  );

  const hoverX = $derived($hoverTime !== null && $hoverTime >= from && $hoverTime <= to ? x($hoverTime) : null);

  // The baseline a tick label is drawn at (clamped like the markup below).
  const tickBaseline = (v: number) => Math.min(height - 1, Math.max(8, y(v) + 3));

  /**
   * Drops tick labels whose baselines would collide: when the plot scale is
   * much larger than the tick values (a PCIe ceiling far below a retained
   * traffic peak), adjacent labels can land a few px apart and overlap.
   * Keeps the first label on each edge and skips later ones within 10px of
   * a kept label; the tick rows are otherwise unchanged.
   */
  function keepSpaced(ticks: AxisTick[]): AxisTick[] {
    const kept: number[] = [];
    return ticks.filter((t) => {
      const b = tickBaseline(t.at);
      if (kept.some((k) => Math.abs(k - b) < 10)) return false;
      kept.push(b);
      return true;
    });
  }

  const leftTickLabels = $derived(keepSpaced(leftTicks));
  const rightTickLabels = $derived(keepSpaced(rightTicks));

  function onMove(e: PointerEvent) {
    const rect = (e.currentTarget as SVGElement).getBoundingClientRect();
    const f = (e.clientX - rect.left) / rect.width;
    hoverTime.set(from + Math.min(1, Math.max(0, f)) * (to - from));
  }
</script>

<div class="w-full" bind:clientWidth={width} style:height="{height}px">
  {#if width > 0}
    <svg
      {width}
      {height}
      class="block overflow-hidden"
      role="img"
      aria-label={label}
      onpointermove={onMove}
      onpointerleave={() => hoverTime.set(null)}
    >
      <line x1="0" x2={width} y1={height - 0.5} y2={height - 0.5} class="stroke-[var(--perf-grid)]" />
      {#each leftTickLabels as t, i (`l${i}`)}
        <text x="2" y={Math.min(height - 1, Math.max(8, y(t.at) + 3))} class="fill-muted-foreground text-[9px]"
          >{t.label}</text
        >
      {/each}
      {#each rightTickLabels as t, i (`r${i}`)}
        <text
          x={width - 2}
          y={Math.min(height - 1, Math.max(8, y(t.at) + 3))}
          text-anchor="end"
          class="fill-muted-foreground text-[9px]">{t.label}</text
        >
      {/each}
      {#each refs as r (r.value)}
        <line x1="0" x2={width} y1={y(r.value)} y2={y(r.value)} class="stroke-[var(--perf-ref)]" />
        {#if r.label}
          <text x={width - 2} y={y(r.value) - 3} text-anchor="end" class="fill-muted-foreground text-[10px]"
            >{r.label}</text
          >
        {/if}
      {/each}
      {#each paths as p, i (i)}
        {#if p.area}
          <path d={p.area} fill={p.s.color} fill-opacity={p.s.fillOpacity ?? 0.14} />
        {/if}
        <path
          d={p.line}
          fill="none"
          stroke={p.s.color}
          stroke-width={p.s.thin ? 1 : 1.5}
          stroke-linejoin="round"
          stroke-linecap="round"
        />
      {/each}
      {#if hoverX !== null}
        <line x1={hoverX} x2={hoverX} y1="0" y2={height} class="stroke-[var(--perf-cursor)]" />
        {#each series as s, i (i)}
          {@const v = valueAt(s.points, $hoverTime!, gapOf(s.points, maxGap))}
          {#if v !== undefined}
            <circle cx={hoverX} cy={y(v)} r="3" fill={s.color} class="stroke-card" stroke-width="1.5" />
          {/if}
        {/each}
      {/if}
      <!-- full-size hit area so hovering empty space works -->
      <rect {width} {height} fill="transparent" />
    </svg>
  {/if}
</div>
