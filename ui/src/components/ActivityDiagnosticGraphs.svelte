<script lang="ts">
  import type { ActivityDiagnostics, ActivityDiagnosticValues, ActivityStatusGroup } from "../lib/types";
  import ActivityComparison, { type ComparisonRow } from "./ActivityComparison.svelte";
  import ActivitySpeedDistribution from "./ActivitySpeedDistribution.svelte";
  import ActivityTimeline, { type TimelineSeries } from "./ActivityTimeline.svelte";
  import SegmentedControl from "./SegmentedControl.svelte";
  import * as Card from "$lib/components/ui/card/index.js";

  let { data, compareModels }: { data: ActivityDiagnostics; compareModels: boolean } = $props();
  type Ratio = keyof Omit<ActivityDiagnosticValues, "latency">;

  const colors = {
    cache: "var(--diagnostic-teal)",
    draft: "var(--diagnostic-purple)",
    reasoning: "var(--diagnostic-amber)",
    p50: "var(--diagnostic-teal)",
    p95: "var(--diagnostic-purple)",
    prefill: "var(--diagnostic-teal)",
    decode: "var(--diagnostic-purple)",
  };
  const statuses = [
    { label: "429 rate limits", color: "var(--diagnostic-amber)" },
    { label: "499 client closed", color: "var(--diagnostic-gray)" },
    { label: "Other 4xx", color: "var(--diagnostic-purple)" },
    { label: "5xx+", color: "var(--diagnostic-red)" },
  ];
  const speedModes = [{ label: "Prefill", key: "prefill" }, { label: "Decode", key: "decode" }] as const;
  const errorGroups = [{ label: "Route", key: "routes" }, { label: "Task", key: "tasks" }] as const;

  const integer = new Intl.NumberFormat();
  const decimal = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 2 });
  const asPercent = (value: number) => value > 0 && value < 0.01 ? "<0.01%" : percent.format(value / 100);
  const asDuration = (value: number) => value >= 1000 ? `${decimal.format(value / 1000)} s` : `${integer.format(value)} ms`;
  const sampleCount = (n: number) => `${integer.format(n)} ${n === 1 ? "sample" : "samples"}`;

  let speedIndex = $state(0);
  let statusIndex = $state(0);
  const timeline = $derived({
    starts: data.buckets.map((bucket) => bucket.start),
    from: data.start,
    to: data.end,
    interval: data.bucket_seconds,
    height: 115,
  });
  const ratioCards = [
    { key: "cache", title: "Cache hit rate", subtitle: "Cached tokens as a share of reported input tokens", denominator: "input tokens" },
    { key: "draft", title: "Speculative decoding acceptance", subtitle: "Accepted tokens as a share of reported draft tokens", denominator: "draft tokens" },
    { key: "reasoning", title: "Reasoning share of output", subtitle: "Reasoning tokens as a share of reported output tokens", denominator: "output tokens" },
  ] as const;

  const ratioSeries = (key: Ratio, label: string): TimelineSeries[] => [{
    label,
    color: colors[key],
    values: data.buckets.map(({ [key]: ratio }) =>
      ratio.denominator ? 100 * ratio.numerator / ratio.denominator : null
    ),
  }];

  function modelRatios(key: Ratio): ComparisonRow[] {
    return data.models.filter((row) => row[key].denominator > 0)
      .sort((a, b) => b[key].denominator - a[key].denominator)
      .map((row) => {
        const { numerator, denominator } = row[key];
        const value = 100 * numerator / denominator;
        return {
          label: row.model || "Unknown model",
          value: asPercent(value),
          detail: `${integer.format(numerator)} of ${integer.format(denominator)} tokens`,
          bars: [{ value, color: colors[key] }],
        };
      });
  }

  const latencySeries: TimelineSeries[] = $derived([
    { label: "p50", color: colors.p50, values: data.buckets.map((row) => row.latency?.p50_ms ?? null) },
    { label: "p95", color: colors.p95, values: data.buckets.map((row) => row.latency?.p95_ms ?? null) },
  ]);
  const modelDurations: ComparisonRow[] = $derived(data.models.flatMap((row) => {
    if (!row.latency) return [];
    const { samples, p50_ms, p95_ms } = row.latency;
    return [{
      label: row.model || "Unknown model",
      value: `${asDuration(p50_ms)} / ${asDuration(p95_ms)}`,
      detail: sampleCount(samples),
      bars: [{ value: p50_ms, color: colors.p50 }, { value: p95_ms - p50_ms, color: colors.p95 }],
    }];
  }).sort((a, b) => b.bars[0].value + b.bars[1].value - a.bars[0].value - a.bars[1].value));

  function statusRow(group: ActivityStatusGroup): ComparisonRow {
    const counts = [0, 0, 0, 0];
    const all = Object.entries(group.errors).sort(([a], [b]) => Number(a) - Number(b));
    for (const [status, count] of all) {
      counts[status === "429" ? 0 : status === "499" ? 1 : Number(status) < 500 ? 2 : 3] += count;
    }
    const errors = counts.reduce((total, value) => total + value, 0);
    return {
      label: group.label,
      value: asPercent(100 * errors / group.requests),
      detail: `${integer.format(errors)} / ${integer.format(group.requests)} requests` +
        (all.length ? ` · ${all.map(([code, count]) => `${code}: ${integer.format(count)}`).join(", ")}` : ""),
      bars: statuses.map((status, i) => ({ color: status.color, value: counts[i] / group.requests })),
    };
  }
  const statusRows = $derived(data[errorGroups[statusIndex].key].map(statusRow)
    .sort((a, b) => b.bars.reduce((sum, bar) => sum + bar.value, 0) - a.bars.reduce((sum, bar) => sum + bar.value, 0)));
</script>

{#snippet ratioCard(card: typeof ratioCards[number])}
  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div>
      <h2 class="pb-0 text-base font-semibold">{card.title}</h2>
      <p class="text-muted-foreground mt-0.5 text-sm">{card.subtitle}</p>
    </div>
    {#if data.buckets.some((row) => row[card.key].denominator > 0)}
      <ActivityTimeline
        {...timeline}
        label={card.title}
        series={ratioSeries(card.key, "Share")}
        maximum={100}
        format={asPercent}
        showZero
        notes={data.buckets.map((row) => row[card.key].denominator
          ? `${integer.format(row[card.key].denominator)} ${card.denominator}`
          : "")}
      />
      {#if compareModels && data.models.length > 1}
        <ActivityComparison label={`${card.title} by model`} rows={modelRatios(card.key)} maximum={100} scroll />
      {/if}
    {:else}
      <p class="text-muted-foreground py-4 text-sm">No requests reported these token counts in this window.</p>
    {/if}
  </Card.Root>
{/snippet}

<div class="diagnostic-graphs grid gap-4 xl:grid-cols-2">
  {@render ratioCard(ratioCards[0])}

  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div>
      <h2 class="pb-0 text-base font-semibold">Request duration</h2>
      <p class="text-muted-foreground mt-0.5 text-sm">Median (p50) and p95 end-to-end duration</p>
    </div>
    {#if modelDurations.length}
      <ActivityTimeline
        {...timeline}
        label="Request duration over time"
        series={latencySeries}
        format={asDuration}
        grouped
        notes={data.buckets.map((row) => row.latency ? sampleCount(row.latency.samples) : "")}
      />
      {#if compareModels && data.models.length > 1}
        <ActivityComparison label="Request duration by model, p50 / p95" rows={modelDurations} scroll />
      {/if}
    {:else}
      <p class="text-muted-foreground py-4 text-sm">No request durations were recorded in this window.</p>
    {/if}
  </Card.Root>

  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="pb-0 text-base font-semibold">Speed vs. prompt size</h2>
        <p class="text-muted-foreground mt-0.5 text-sm">Speed distribution by uncached input tokens</p>
      </div>
      <SegmentedControl items={speedModes} selected={speedIndex} onSelect={(i) => speedIndex = i} />
    </div>
    {#if data.prompt_sizes.some((size) => size[speedModes[speedIndex].key].samples > 0)}
      <ActivitySpeedDistribution sizes={data.prompt_sizes} mode={speedModes[speedIndex].key} color={colors[speedModes[speedIndex].key]} />
    {:else}
      <p class="text-muted-foreground py-4 text-sm">No requests reported both uncached input size and this speed.</p>
    {/if}
  </Card.Root>

  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div class="flex flex-wrap items-start justify-between gap-2">
      <div>
        <h2 class="pb-0 text-base font-semibold">HTTP error rate</h2>
        <p class="text-muted-foreground mt-0.5 text-sm">Error responses as a share of recorded requests</p>
      </div>
      <SegmentedControl items={errorGroups} selected={statusIndex} onSelect={(i) => statusIndex = i} />
    </div>
    {#if statusRows.length}
      <div class="text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-xs">
        {#each statuses as status (status.label)}
          <span class="inline-flex items-center gap-1.5"><span class="size-2 rounded-[2px]" style:background={status.color}></span>{status.label}</span>
        {/each}
      </div>
      <ActivityComparison label={`HTTP error rate by ${errorGroups[statusIndex].label.toLowerCase()}`} rows={statusRows} scroll />
    {:else}
      <p class="text-muted-foreground py-4 text-sm">No requests were recorded in this window.</p>
    {/if}
  </Card.Root>

  {@render ratioCard(ratioCards[1])}
  {@render ratioCard(ratioCards[2])}
</div>

<style>
  .diagnostic-graphs {
    --diagnostic-teal: #20968e;
    --diagnostic-purple: #5268d6;
    --diagnostic-amber: #d38d2e;
    --diagnostic-gray: #64748b;
    --diagnostic-red: #da645b;
  }
  :global(.dark) .diagnostic-graphs {
    --diagnostic-teal: #45b9ac;
    --diagnostic-purple: #8597fb;
    --diagnostic-amber: #efb860;
    --diagnostic-gray: #94a3b8;
    --diagnostic-red: #fb8579;
  }
</style>
