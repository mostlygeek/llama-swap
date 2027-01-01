<script lang="ts">
  import type { ActivityDiagnostics, ActivityDiagnosticValues, ActivityStatusGroup } from "../lib/types";
  import ActivityComparison, { type ComparisonRow } from "./ActivityComparison.svelte";
  import ActivityModelDots, { type ModelDot } from "./ActivityModelDots.svelte";
  import ActivitySpeedDistribution from "./ActivitySpeedDistribution.svelte";
  import ActivityTimeline, { type TimelineSeries } from "./ActivityTimeline.svelte";
  import SegmentedControl from "./SegmentedControl.svelte";
  import * as Card from "$lib/components/ui/card/index.js";
  import { niceMax } from "../lib/perfData";

  let { data, compareModels, showTokens = true }: {
    data: ActivityDiagnostics;
    compareModels: boolean;
    /** Whether to include the graphs about prompts and generated text. */
    showTokens?: boolean;
  } = $props();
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
    { key: "cache", title: "Cache hit rate", subtitle: "Share of reported input tokens served from cache", numerator: "cached", denominator: "input tokens" },
    { key: "draft", title: "Speculative decoding acceptance", subtitle: "Share of reported draft tokens the model kept", numerator: "accepted", denominator: "draft tokens" },
    { key: "reasoning", title: "Reasoning share of output", subtitle: "Share of reported output tokens used for reasoning", numerator: "reasoning", denominator: "output tokens" },
  ] as const;

  const ratioSeries = (key: Ratio, label: string): TimelineSeries[] => [{
    label,
    color: colors[key],
    values: data.buckets.map(({ [key]: ratio }) =>
      ratio.denominator ? 100 * ratio.numerator / ratio.denominator : null
    ),
  }];

  function modelRatios(card: typeof ratioCards[number]): ModelDot[] {
    return data.models.flatMap((row) => {
      const { numerator, denominator } = row[card.key];
      if (!denominator) return [];
      return [{
        model: row.model || "Unknown model",
        first: 100 * numerator / denominator,
        detail: `${integer.format(numerator)} ${card.numerator} / ${integer.format(denominator)} ${card.denominator}`,
      }];
    }).sort((a, b) => b.first - a.first);
  }

  const latencySeries: TimelineSeries[] = $derived([
    { label: "Median (p50)", color: colors.p50, values: data.buckets.map((row) => row.latency?.p50_ms ?? null) },
    { label: "95th percentile (p95)", color: colors.p95, values: data.buckets.map((row) => row.latency?.p95_ms ?? null) },
  ]);
  const modelDurations = $derived(data.models.flatMap((row) => {
    if (!row.latency) return [];
    const { samples, p50_ms, p95_ms } = row.latency;
    return [{
      model: row.model || "Unknown model",
      first: p50_ms,
      second: p95_ms,
      detail: sampleCount(samples),
    }];
  }).sort((a, b) => b.second - a.second));
  const durationScale = $derived(niceMax(modelDurations[0]?.second ?? 0));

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
  {@const models = modelRatios(card)}
  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div>
      <h2 class="pb-0 text-base font-semibold">{card.title}</h2>
      <p class="text-muted-foreground mt-0.5 text-sm">{card.subtitle}</p>
    </div>
    <ActivityTimeline
      {...timeline}
      emptyMessage={data.buckets.some((row) => row[card.key].denominator > 0) ? undefined : "No requests reported these token counts in this window."}
      label={card.title}
      series={ratioSeries(card.key, card.title)}
      maximum={100}
      format={asPercent}
      trend="line"
      notes={data.buckets.map((row) => row[card.key].denominator
        ? `${integer.format(row[card.key].numerator)} ${card.numerator} / ${integer.format(row[card.key].denominator)} ${card.denominator}`
        : "")}
    />
    {#if compareModels && models.length}
      <ActivityModelDots label={`${card.title} by model`} valueLabel="Share" rows={models}
        maximum={100} format={asPercent} colors={[colors[card.key]]} />
    {/if}
  </Card.Root>
{/snippet}

<div class="diagnostic-graphs grid gap-4 xl:grid-cols-2">
  {#if showTokens}{@render ratioCard(ratioCards[0])}{/if}

  <Card.Root class="min-w-0 gap-3 p-4 sm:p-5">
    <div>
      <h2 class="pb-0 text-base font-semibold">Request duration</h2>
      <p class="text-muted-foreground mt-0.5 text-sm">Median duration and the time within which 95% of requests finished</p>
    </div>
    <ActivityTimeline
      {...timeline}
      emptyMessage={modelDurations.length ? undefined : "No request durations were recorded in this window."}
      label="Request duration over time"
      series={latencySeries}
      format={asDuration}
      trend="band"
      notes={data.buckets.map((row) => row.latency ? sampleCount(row.latency.samples) : "")}
    />
    {#if compareModels && modelDurations.length}
      <ActivityModelDots label="Request duration by model, median / p95" valueLabel="Median / p95" rows={modelDurations}
        maximum={durationScale} format={asDuration} colors={[colors.p50, colors.p95]} />
    {/if}
  </Card.Root>

  {#if showTokens}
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
  {/if}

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

  {#if showTokens}
    {@render ratioCard(ratioCards[1])}
    {@render ratioCard(ratioCards[2])}
  {/if}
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
