<script lang="ts">
  import { hoverTime } from "./hover";
  import { isDarkMode } from "../../stores/theme";
  import { gapOf, type Points } from "../../lib/perfData";

  interface Props {
    /** utilization per core, in core order */
    cores: Points[];
    from: number;
    to: number;
    maxGap: number;
    /** the core under the pointer, or null */
    hoverCore?: number | null;
  }

  let { cores, from, to, maxGap, hoverCore = $bindable(null) }: Props = $props();

  let width = $state(0);
  let canvas: HTMLCanvasElement | undefined = $state();

  // rows shrink as cores grow, so 8 and 64 cores both fit
  const rowH = $derived(Math.max(3, Math.min(10, Math.floor(160 / Math.max(1, cores.length)))));
  const height = $derived(rowH * cores.length);

  type RGB = [number, number, number];

  function rgbOf(color: string, fallback: RGB): RGB {
    const m = color.trim().match(/^#([0-9a-f]{6})$/i);
    if (!m) return fallback;
    const n = parseInt(m[1], 16);
    return [(n >> 16) & 255, (n >> 8) & 255, n & 255];
  }

  // thermal ramp (red -> orange -> yellow) from --heat-lo/mid/hi, defined on
  // the wrapper for the active theme below
  const FALLBACK_STOPS: RGB[] = [
    [220, 38, 38],
    [249, 115, 22],
    [251, 191, 36],
  ];
  function heatStops(canvas: HTMLCanvasElement): RGB[] {
    const cs = getComputedStyle(canvas);
    return [
      rgbOf(cs.getPropertyValue("--heat-lo"), FALLBACK_STOPS[0]),
      rgbOf(cs.getPropertyValue("--heat-mid"), FALLBACK_STOPS[1]),
      rgbOf(cs.getPropertyValue("--heat-hi"), FALLBACK_STOPS[2]),
    ];
  }

  function heatOf(stops: RGB[], f: number): RGB {
    const [lo, mid, hi] = stops;
    const mix = (a: RGB, b: RGB, t: number): RGB => [
      Math.round(a[0] + (b[0] - a[0]) * t),
      Math.round(a[1] + (b[1] - a[1]) * t),
      Math.round(a[2] + (b[2] - a[2]) * t),
    ];
    return f < 0.5 ? mix(lo, mid, f * 2) : mix(mid, hi, (f - 0.5) * 2);
  }

  $effect(() => {
    void $isDarkMode;
    if (!canvas || width === 0) return;
    const dpr = window.devicePixelRatio || 1;
    canvas.width = Math.round(width * dpr);
    canvas.height = Math.round(height * dpr);
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, width, height);

    const stops = heatStops(canvas);
    const span = to - from;
    const x = (t: number) => ((t - from) / span) * width;

    cores.forEach((p, row) => {
      const top = row * rowH;
      const gap = gapOf(p, maxGap);
      for (let i = 0; i < p.t.length; i++) {
        // a reading covers the interval before it
        const prev = i > 0 && p.t[i] - p.t[i - 1] <= gap ? p.t[i - 1] : p.t[i] - gap / 2;
        const x0 = Math.max(0, x(prev));
        const x1 = x(p.t[i]);
        if (x1 <= 0) continue;
        const f = Math.min(1, Math.max(0, p.v[i] / 100));
        const [r, g, b] = heatOf(stops, f);
        ctx.fillStyle = `rgba(${r},${g},${b},${(0.06 + 0.94 * Math.pow(f, 0.75)).toFixed(3)})`;
        // 1px gap between rows keeps them readable
        ctx.fillRect(x0, top, Math.max(1, x1 - x0 + 0.5), rowH - (rowH > 4 ? 1 : 0));
      }
    });
  });

  const hoverX = $derived(
    $hoverTime !== null && $hoverTime >= from && $hoverTime <= to ? ((($hoverTime - from) / (to - from)) * width) : null,
  );

  function onMove(e: PointerEvent) {
    const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
    const f = Math.min(1, Math.max(0, (e.clientX - rect.left) / rect.width));
    hoverTime.set(from + f * (to - from));
    const row = Math.floor((e.clientY - rect.top) / rowH);
    hoverCore = row >= 0 && row < cores.length ? row : null;
  }
</script>

<div
  class="heat relative w-full"
  bind:clientWidth={width}
  style:height="{height}px"
  role="img"
  aria-label="CPU utilization per core over time"
  onpointermove={onMove}
  onpointerleave={() => {
    hoverTime.set(null);
    hoverCore = null;
  }}
>
  <canvas bind:this={canvas} class="block" style:width="{width}px" style:height="{height}px"></canvas>
  {#if hoverX !== null}
    <div class="pointer-events-none absolute inset-y-0 w-px bg-[var(--perf-cursor)]" style:left="{hoverX}px"></div>
  {/if}
  {#if hoverCore !== null}
    <div
      class="pointer-events-none absolute inset-x-0 outline outline-1 outline-[var(--perf-cursor)]"
      style:top="{hoverCore * rowH}px"
      style:height="{rowH}px"
    ></div>
  {/if}
</div>

<style>
  /* utilization heat ramp: red at low load, orange mid, yellow at full; dark
     mode shifts brighter so hot cores pop against the card */
  .heat {
    --heat-lo: #dc2626;
    --heat-mid: #f97316;
    --heat-hi: #fbbf24;
  }
  :global(.dark) .heat {
    --heat-lo: #ef4444;
    --heat-mid: #fb923c;
    --heat-hi: #fde047;
  }
</style>
