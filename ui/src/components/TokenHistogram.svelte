<script lang="ts">
  import type { Writable } from "svelte/store";
  import type { HistogramData } from "../lib/types";

  let {
    data,
    trimmed = null,
    excludeOutliers,
    unit = "tokens/sec",
    colorClass = "text-blue-500 dark:text-blue-400",
  }: {
    data: HistogramData;
    /** re-binned over only the values up to data.p99; omitted by older backends */
    trimmed?: HistogramData | null;
    /** store shared by all charts on the page so one toggle drives them all */
    excludeOutliers: Writable<boolean>;
    unit?: string;
    colorClass?: string;
  } = $props();

  const height = 250;
  const padding = { top: 30, right: 20, bottom: 40, left: 75 };
  const viewBoxWidth = 1200;
  const chartWidth = viewBoxWidth - padding.left - padding.right;
  const chartHeight = height - padding.top - padding.bottom;

  // Falls back to the full histogram when the backend predates trimmed data.
  let view = $derived($excludeOutliers && trimmed ? trimmed : data);

  let maxCount = $derived(Math.max(...view.bins));
  let barWidth = $derived(chartWidth / view.bins.length);
  let range = $derived(view.max - view.min);

  function getXPosition(value: number): number {
    return padding.left + ((value - view.min) / range) * chartWidth;
  }
</script>

<div class="w-full">
  <svg viewBox="0 0 {viewBoxWidth} {height}" class="w-full h-auto" preserveAspectRatio="xMidYMid meet">
    <!-- Y-axis -->
    <line
      x1={padding.left}
      y1={padding.top}
      x2={padding.left}
      y2={height - padding.bottom}
      stroke="currentColor"
      stroke-width="1"
      opacity="0.3"
    />

    <!-- Y-axis ticks and labels -->
    {#each [0, 0.5, 1] as fraction}
      {@const tickCount = Math.round(maxCount * fraction)}
      {@const tickY = height - padding.bottom - fraction * chartHeight}
      <line
        x1={padding.left - 8}
        y1={tickY}
        x2={padding.left}
        y2={tickY}
        stroke="currentColor"
        stroke-width="1"
        opacity="0.4"
      />
      <text x={padding.left - 10} y={tickY + 10} font-size="26" fill="currentColor" opacity="0.8" text-anchor="end">
        {tickCount}
      </text>
    {/each}

    <!-- X-axis -->
    <line
      x1={padding.left}
      y1={height - padding.bottom}
      x2={viewBoxWidth - padding.right}
      y2={height - padding.bottom}
      stroke="currentColor"
      stroke-width="1"
      opacity="0.3"
    />

    <!-- Histogram bars -->
    {#each view.bins as count, i}
      {@const barHeight = maxCount > 0 ? (count / maxCount) * chartHeight : 0}
      {@const x = padding.left + i * barWidth}
      {@const y = height - padding.bottom - barHeight}
      {@const binStart = view.min + i * view.binSize}
      {@const binEnd = binStart + view.binSize}
      <g>
        <rect
          {x}
          {y}
          width={Math.max(barWidth - 1, 1)}
          height={barHeight}
          fill="currentColor"
          opacity="0.6"
          class="{colorClass} hover:opacity-90 transition-opacity cursor-pointer"
        />
        <title>{`${binStart.toFixed(1)} - ${binEnd.toFixed(1)} ${unit}\nCount: ${count}`}</title>
      </g>
    {/each}

    <!-- Percentile lines -->
    <line
      x1={getXPosition(view.p50)}
      y1={padding.top}
      x2={getXPosition(view.p50)}
      y2={height - padding.bottom}
      stroke="currentColor"
      stroke-width="2"
      stroke-dasharray="4 2"
      opacity="0.7"
      class="text-gray-600 dark:text-gray-400"
    />

    <line
      x1={getXPosition(view.p95)}
      y1={padding.top}
      x2={getXPosition(view.p95)}
      y2={height - padding.bottom}
      stroke="currentColor"
      stroke-width="2"
      stroke-dasharray="4 2"
      opacity="0.7"
      class="text-orange-500 dark:text-orange-400"
    />

    <line
      x1={getXPosition(view.p99)}
      y1={padding.top}
      x2={getXPosition(view.p99)}
      y2={height - padding.bottom}
      stroke="currentColor"
      stroke-width="2"
      stroke-dasharray="4 2"
      opacity="0.7"
      class="text-green-500 dark:text-green-400"
    />

    <!-- X-axis labels -->
    <text x={padding.left} y={height - 8} font-size="26" fill="currentColor" opacity="0.8" text-anchor="start">
      {view.min.toFixed(1)}
    </text>

    <text
      x={viewBoxWidth - padding.right}
      y={height - 8}
      font-size="26"
      fill="currentColor"
      opacity="0.8"
      text-anchor="end"
    >
      {view.max.toFixed(1)}
    </text>
  </svg>
</div>
