<script lang="ts">
  import type { ActivityOverview } from "../lib/types";
  import * as Card from "$lib/components/ui/card/index.js";
  import { formatActivityRange } from "$lib/activityTime";
  import SegmentedControl from "./SegmentedControl.svelte";

  type Bucket = ActivityOverview["buckets"][number];
  let { overview }: { overview: ActivityOverview } = $props();

  const modes = [{ label: "Total" }, { label: "Input" }, { label: "Output" }] as const;
  let mode = $state(0);
  let activeStart = $state<number | undefined>(undefined);
  let grid = $state<HTMLDivElement | null>(null);
  const hour = 3600;
  const number = new Intl.NumberFormat();
  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const clock = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const shortDate = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric" });

  const calendar = $derived(Boolean(overview.hourly_tokens?.length));
  const buckets = $derived(overview.hourly_tokens ?? overview.buckets);
  const interval = $derived(calendar ? hour : overview.bucket_seconds);
  const byStart = $derived(new Map(buckets.map((bucket, index) => [bucket.start, index])));
  const hours = Array.from({ length: 24 }, (_, i) => i);
  const layout = $derived.by(() => {
    const dates = new Map<string, { index: number; date: Date; hours: Bucket[][] }>();
    const positions = new Map<number, { day: number; hour: number }>();
    for (const bucket of buckets) {
      const date = new Date(bucket.start * 1000);
      const key = `${date.getFullYear()}/${date.getMonth()}/${date.getDate()}`;
      let day = dates.get(key);
      if (!day) {
        day = { index: dates.size, date, hours: hours.map(() => []) };
        dates.set(key, day);
      }
      const hour = date.getHours();
      day.hours[hour].push(bucket);
      positions.set(bucket.start, { day: day.index, hour });
    }
    return { days: [...dates.values()], positions };
  });
  const ticks = $derived(new Set(Array.from({ length: 5 }, (_, i) =>
    Math.round(i * ((calendar ? layout.days.length : buckets.length) - 1) / 4))));
  const value = (bucket: Bucket) => mode === 1 ? bucket.input_tokens : mode === 2
    ? bucket.output_tokens : bucket.input_tokens + bucket.output_tokens;
  const ceiling = $derived(Math.max(0, ...buckets.map(value)));
  const active = $derived(buckets[byStart.get(activeStart ?? -1) ?? -1] ??
    buckets.findLast((bucket) => value(bucket) > 0) ?? buckets.at(-1));
  const shades = [0, 22, 42, 65, 85, 100];

  function color(level: number) {
    return `color-mix(in oklch, var(--primary) ${shades[level]}%, var(--muted))`;
  }

  function level(bucket: Bucket) {
    const amount = value(bucket);
    return amount > 0 ? Math.ceil(5 * Math.sqrt(amount / ceiling)) : 0;
  }

  function bucketTime(bucket: Bucket) {
    const index = byStart.get(bucket.start)!;
    const position = layout.positions.get(bucket.start)!;
    const repeatedHour = calendar && layout.days[position.day].hours[position.hour].length > 1;
    return formatActivityRange(Math.max(overview.start, bucket.start), buckets[index + 1]?.start ?? overview.end, repeatedHour);
  }

  function handleKeys(event: KeyboardEvent, bucket: Bucket) {
    const dx = Number(event.key === "ArrowRight") - Number(event.key === "ArrowLeft");
    const dy = calendar ? Number(event.key === "ArrowDown") - Number(event.key === "ArrowUp") : 0;
    if (!dx && !dy) return;
    event.preventDefault();
    let next: Bucket | undefined;
    if (calendar) {
      let { day, hour } = layout.positions.get(bucket.start)!;
      const cell = layout.days[day].hours[hour];
      if (dy) next = cell[cell.indexOf(bucket) + dy];
      while (!next) {
        day += dx;
        hour += dy;
        const candidates = layout.days[day]?.hours[hour];
        if (!candidates) break;
        next = dy < 0 ? candidates.at(-1) : candidates[0];
      }
    } else {
      next = buckets[byStart.get(bucket.start)! + dx];
    }
    if (next) grid?.querySelector<HTMLButtonElement>(`[data-bucket="${next.start}"]`)?.focus();
  }
</script>

{#snippet cell(bucket: Bucket)}
    <button
      type="button"
      data-bucket={bucket.start}
      class="heatmap-cell h-full min-w-0 flex-1 rounded-[2px] outline-none hover:ring-1 hover:ring-inset hover:ring-foreground focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-foreground"
      style:--bucket-color={color(level(bucket))}
      tabindex={active?.start === bucket.start ? 0 : -1}
      aria-label={`${bucketTime(bucket)}: ${number.format(value(bucket))} ${modes[mode].label.toLowerCase()} tokens`}
      onpointerenter={() => activeStart = bucket.start}
      onfocus={() => activeStart = bucket.start}
      onclick={() => activeStart = bucket.start}
      onkeydown={(event) => handleKeys(event, bucket)}
    ></button>
{/snippet}

<Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
  <div class="flex flex-wrap items-start justify-between gap-3">
    <div>
      <h2 class="pb-0 text-base font-semibold">Token heatmap</h2>
      <p class="text-muted-foreground mt-0.5 text-sm">
        {calendar ? "Tokens by date and local hour" : `Tokens per ${interval === hour ? "hour" : `${interval / 60} minutes`}`}
      </p>
    </div>
    <SegmentedControl items={modes} selected={mode} onSelect={(i) => mode = i} />
  </div>

  <div bind:this={grid} class="overflow-x-auto" role="group" aria-label="Token heatmap time buckets">
    {#if calendar}
      <div
        class="grid items-center gap-px"
        style:grid-template-columns={`2.3rem repeat(${layout.days.length}, minmax(7px, 1fr))`}
      >
        <span></span>
        {#each layout.days as day, i (day.date.getTime())}
          <span class="text-muted-foreground mb-1 flex h-3 items-center whitespace-nowrap text-[10px] tabular-nums"
            class:justify-end={i === layout.days.length - 1} aria-hidden="true">
            {#if ticks.has(i)}{shortDate.format(day.date)}{/if}
          </span>
        {/each}
        {#each hours as time (time)}
          <span class="text-muted-foreground flex h-[7px] items-center text-[10px] tabular-nums" aria-hidden="true">
            {#if time % 4 === 0}{String(time).padStart(2, "0")}:00{/if}
          </span>
          {#each layout.days as day (day.date.getTime())}
            <div class="flex h-[7px] gap-px">
              {#each day.hours[time] as bucket (bucket.start)}{@render cell(bucket)}{/each}
            </div>
          {/each}
        {/each}
      </div>
    {:else}
      <div class="flex h-3 gap-0.5">
        {#each buckets as bucket (bucket.start)}{@render cell(bucket)}{/each}
      </div>
      <div class="text-muted-foreground mt-1.5 flex justify-between text-[10px] tabular-nums" aria-hidden="true">
        {#each ticks as index (index)}
          <span>{clock.format(buckets[index].start * 1000)}</span>
        {/each}
      </div>
    {/if}
  </div>

  <div class="text-muted-foreground flex flex-wrap items-center justify-between gap-2 text-xs tabular-nums">
    <div class="flex min-w-0 flex-wrap gap-x-3 gap-y-1">
      {#if active}
        <span>{bucketTime(active)}</span>
        <span><strong class="text-foreground font-medium">{number.format(value(active))}</strong> {modes[mode].label.toLowerCase()} tokens</span>
        <span>{number.format(active.requests)} {active.requests === 1 ? "request" : "requests"}</span>
      {/if}
    </div>
    {#if ceiling > 0}
      <div class="flex shrink-0 items-center gap-1.5" aria-label={`Color intensity ranges from zero to ${number.format(ceiling)} tokens`}>
        <span>0</span>
        {#each shades as shade, i (shade)}
          <span class="size-2.5 rounded-[2px]" style:background-color={color(i)}></span>
        {/each}
        <span>{compact.format(ceiling)}</span>
      </div>
    {/if}
  </div>
</Card.Root>

<style>
  .heatmap-cell {
    background-color: var(--bucket-color);
  }

  @media (prefers-reduced-motion: no-preference) {
    .heatmap-cell {
      transition: background-color 280ms ease-out;
    }
    @starting-style {
      .heatmap-cell {
        background-color: var(--muted);
      }
    }
  }
</style>
