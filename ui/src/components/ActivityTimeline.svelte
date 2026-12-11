<script lang="ts" module>
  export interface TimelineSeries {
    label: string;
    color: string;
    values: (number | null)[];
  }
</script>

<script lang="ts">
  import { niceMax } from "../lib/perfData";

  interface Props {
    label: string;
    starts: number[];
    from: number;
    to: number;
    interval: number;
    series: TimelineSeries[];
    height?: number;
    grouped?: boolean;
    maximum?: number;
    format?: (value: number) => string;
    notes?: string[];
    showZero?: boolean;
  }

  let { label, starts, from, to, interval, series, height = 158, grouped = false, maximum, format, notes, showZero = false }: Props = $props();
  let active = $state<number | null>(null);
  let keyboardIndex = $state(0);
  const peak = $derived(Math.max(...starts.map((_, i) => grouped
    ? Math.max(...series.map((item) => item.values[i] ?? 0))
    : series.reduce((sum, item) => sum + (item.values[i] ?? 0), 0))));
  const max = $derived(maximum ?? Math.ceil(niceMax(peak / 4)) * 4);
  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const number = new Intl.NumberFormat();
  const date = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });
  const utcDate = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", timeZone: "UTC" });
  const time = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
  const dateTime = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
  const tickIndexes = $derived(Array.from({ length: 5 }, (_, i) => Math.round(i * (starts.length - 1) / 4)));

  function tickLabel(i: number) {
    const t = starts[i] * 1000;
    if (interval <= 3600) return time.format(t);
    return interval === 86400 ? utcDate.format(t) : date.format(t);
  }

  function detail(i: number) {
    const start = Math.max(from, starts[i]);
    const end = Math.min(to, starts[i] + interval);
    if (interval === 86400 && start === starts[i] && end - start === interval) return `${tickLabel(i)} UTC`;
    return dateTime.formatRange(start * 1000, end * 1000);
  }

  const inspected = $derived(active !== null && active < starts.length ? active : null);

  function readout(value: number | null) {
    return value === null ? "No data" : (format ?? number.format)(value);
  }
</script>

<div>
  <div class="text-muted-foreground mb-4 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs">
    {#each series as item (item.label)}
      <span class="inline-flex items-center gap-1.5 whitespace-nowrap">
        <span class="size-2 rounded-[2px]" style:background={item.color}></span>{item.label}
      </span>
    {/each}
  </div>

  <div class="grid grid-cols-[2.65rem_minmax(0,1fr)] gap-x-2">
    <div class="text-muted-foreground -my-1.5 flex flex-col justify-between text-right text-[10px] tabular-nums" aria-hidden="true">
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
        value={keyboardIndex}
        aria-label={label}
        aria-valuetext={[`${detail(keyboardIndex)}.`, ...series.map((item) => `${item.label}: ${readout(item.values[keyboardIndex])}`), notes?.[keyboardIndex]].filter(Boolean).join(" ")}
        onfocus={() => active = keyboardIndex}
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
        class="relative flex h-full px-0.5"
        aria-hidden="true"
        onpointermove={(event) => {
          const bounds = event.currentTarget.getBoundingClientRect();
          active = Math.max(0, Math.min(starts.length - 1, Math.floor((event.clientX - bounds.left) / bounds.width * starts.length)));
        }}
        onpointerleave={() => active = null}
      >
        {#each starts as start, i (start)}
          <div class="relative flex min-w-0 flex-1 px-px sm:px-[2px]" class:items-end={grouped} class:flex-col-reverse={!grouped} class:bg-accent={inspected === i}>
            {#each series as item (item.label)}
              {@const value = item.values[i]}
              <span
                class="block" class:flex-1={grouped}
                style:height={`${(value ?? 0) / max * 100}%`}
                style:min-height={showZero && value === 0 ? "1px" : undefined}
                style:background={item.color}
              ></span>
            {/each}
          </div>
        {/each}
      </div>
      {#if inspected !== null}
        <div
          class="border-border bg-popover text-popover-foreground pointer-events-none absolute top-2 z-10 min-w-36 rounded-lg border px-3 py-2 text-xs shadow-md"
          class:left-2={inspected > starts.length / 2}
          class:right-2={inspected <= starts.length / 2}
          aria-hidden="true"
        >
          <p class="mb-1 font-medium">{detail(inspected)}</p>
          {#each series as item (item.label)}
            <div class="text-muted-foreground flex justify-between gap-4">
              <span>{item.label}</span><span class="text-foreground tabular-nums">{readout(item.values[inspected])}</span>
            </div>
          {/each}
          {#if notes?.[inspected]}<p class="text-muted-foreground mt-1">{notes[inspected]}</p>{/if}
        </div>
      {/if}
    </div>
    <div class="text-muted-foreground col-start-2 mt-2 flex justify-between text-[10px] tabular-nums" aria-hidden="true">
      {#each tickIndexes as i, index (index)}
        <span class:hidden={index % 2 === 1} class:sm:inline={index % 2 === 1}>{tickLabel(i)}</span>
      {/each}
    </div>
  </div>
</div>
