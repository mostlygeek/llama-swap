<script lang="ts">
  import type { ActivityOverview, ActivityUsage } from "../lib/types";
  import type { Modality } from "../lib/modality";
  import { bucketLabel } from "../lib/activityTime";
  import ActivityComparison from "./ActivityComparison.svelte";
  import ActivityModelUsage from "./ActivityModelUsage.svelte";
  import ActivityTimeline, { type TimelineSeries } from "./ActivityTimeline.svelte";
  import * as Card from "$lib/components/ui/card/index.js";

  /** Graphs for tasks that token counts say little about. */
  let { overview, modality, showModelBreakdown = true }: {
    overview: ActivityOverview;
    modality: Exclude<Modality, "text">;
    showModelBreakdown?: boolean;
  } = $props();

  interface View {
    /** What the tasks made. */
    output: { title: string; unit: string; value: (usage: ActivityUsage) => number };
    /** The time it took to make one, from the tasks that said how many they made. */
    pace: { title: string; subtitle: string; ms: (usage: ActivityUsage) => number; per: (usage: ActivityUsage) => number };
  }
  const requests: View = {
    output: { title: "Completed requests", unit: "requests", value: (u) => u.completed },
    pace: { title: "Request duration", subtitle: "Average time of a completed request", ms: (u) => u.completed_ms, per: (u) => u.completed },
  };
  const views: Record<Exclude<Modality, "text">, View> = {
    image: {
      output: { title: "Images", unit: "images", value: (u) => u.items },
      pace: { title: "Time per image", subtitle: "Average time to make one image", ms: (u) => u.items_ms, per: (u) => u.items },
    },
    video: {
      output: { title: "Video length", unit: "seconds", value: (u) => u.media_seconds },
      pace: { title: "Time per second of video", subtitle: "Average time to make one second of video", ms: (u) => u.media_ms, per: (u) => u.media_seconds },
    },
    audio: requests,
    embedding: { output: { title: "Embeddings", unit: "embeddings", value: (u) => u.items }, pace: requests.pace },
    other: requests,
  };
  const view = $derived(views[modality]);

  const colors = {
    output: "var(--task-output)",
    pace: "var(--task-pace)",
    completed: "var(--task-completed)",
    failed: "var(--task-failed)",
    cancelled: "var(--task-cancelled)",
  };
  const compact = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const integer = new Intl.NumberFormat();
  const decimal = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  function asDuration(ms: number) {
    if (ms < 1000) return `${integer.format(Math.round(ms))} ms`;
    if (ms < 120_000) return `${decimal.format(ms / 1000)} s`;
    if (ms < 7_200_000) return `${decimal.format(ms / 60_000)} min`;
    return `${decimal.format(ms / 3_600_000)} h`;
  }
  const pace = (usage: ActivityUsage) => view.pace.per(usage) > 0 ? view.pace.ms(usage) / view.pace.per(usage) : null;
  const cancelled = (usage: ActivityUsage) => Math.max(0, usage.requests - usage.completed - usage.failed);

  const sum = (value: (usage: ActivityUsage) => number) => overview.models.reduce((total, model) => total + value(model), 0);
  const total = $derived({
    requests: sum((u) => u.requests),
    completed: sum((u) => u.completed),
    failed: sum((u) => u.failed),
    cancelled: sum(cancelled),
    busy: sum((u) => u.completed_ms),
    tokens: sum((u) => u.input_tokens),
    output: sum(view.output.value),
    paceMs: sum(view.pace.ms),
    pacePer: sum(view.pace.per),
  });
  const summary = $derived([
    {
      label: "Requests", color: colors.completed, value: integer.format(total.requests),
      caption: `${integer.format(total.failed)} failed, ${integer.format(total.cancelled)} cancelled`,
    },
    modality === "video"
      ? { label: "Video length", color: colors.output, value: asDuration(total.output * 1000), caption: `${integer.format(total.completed)} ${total.completed === 1 ? "video" : "videos"}` }
      : { label: view.output.title, color: colors.output, value: compact.format(total.output), caption: "Made in this window" },
    {
      label: view.pace.title, color: colors.pace,
      value: total.pacePer > 0 ? asDuration(total.paceMs / total.pacePer) : "–", caption: "Average",
    },
    modality === "embedding"
      ? { label: "Input tokens", color: undefined, value: compact.format(total.tokens), caption: "Read by models" }
      : { label: "Total time", color: undefined, value: asDuration(total.busy), caption: "Spent on completed requests" },
  ]);

  const timeline = $derived({
    starts: overview.buckets.map((bucket) => bucket.start),
    from: overview.start,
    to: overview.end,
    interval: overview.bucket_seconds,
  });
  const perBucket = $derived(bucketLabel(overview.bucket_seconds));
  const outcomes: TimelineSeries[] = $derived([
    { label: "Completed", color: colors.completed, values: overview.buckets.map((b) => b.completed) },
    { label: "Failed", color: colors.failed, values: overview.buckets.map((b) => b.failed) },
    { label: "Cancelled", color: colors.cancelled, values: overview.buckets.map(cancelled) },
  ]);
  const showSizes = $derived(modality === "image" || modality === "video");
  const sizes = $derived((overview.sizes ?? []).map((size) => ({
    label: `${size.width}×${size.height}`,
    value: `${integer.format(size.items)} ${modality === "video" ? (size.items === 1 ? "video" : "videos") : (size.items === 1 ? "image" : "images")}`,
    bars: [{ value: size.items, color: colors.output }],
  })));
  const nothing = $derived(total.requests === 0 ? "No activity for this time window and model selection." : undefined);
</script>

{#snippet heading(title: string, subtitle: string)}
  <div>
    <h2 class="pb-0 text-base font-semibold">{title}</h2>
    <p class="text-muted-foreground mt-0.5 text-sm">{subtitle}</p>
  </div>
{/snippet}

{#snippet outputCard()}
  <Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
    {@render heading(view.output.title, `${view.output.unit[0].toUpperCase()}${view.output.unit.slice(1)} per ${perBucket}`)}
    <ActivityTimeline
      {...timeline}
      label={`${view.output.title} by time`}
      series={[{ label: view.output.title, color: colors.output, values: overview.buckets.map(view.output.value) }]}
      height={172}
      emptyMessage={nothing ?? (total.output === 0 ? `No request reported its ${view.output.unit} in this window.` : undefined)}
    />
  </Card.Root>
{/snippet}

{#snippet modelCard()}
  <ActivityModelUsage
    models={overview.models.map((model) => ({ model: model.model, value: view.output.value(model) }))}
    subtitle={`Share of ${view.output.unit}${modality === "video" ? " of video" : ""}`}
    unit={view.output.unit}
  />
{/snippet}

{#snippet paceCard()}
  <Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
    {@render heading(view.pace.title, view.pace.subtitle)}
    <ActivityTimeline
      {...timeline}
      label={`${view.pace.title} by time`}
      series={[{ label: view.pace.title, color: colors.pace, values: overview.buckets.map(pace) }]}
      format={asDuration}
      trend="line"
      height={125}
      emptyMessage={nothing ?? (total.pacePer === 0 ? "No completed request reported this." : undefined)}
    />
  </Card.Root>
{/snippet}

{#snippet outcomesCard()}
  <Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
    {@render heading("Outcomes", `Requests per ${perBucket}`)}
    <ActivityTimeline {...timeline} label="Outcomes by time" series={outcomes} height={125} emptyMessage={nothing} />
  </Card.Root>
{/snippet}

{#snippet sizesCard()}
  <Card.Root class="min-w-0 gap-4 p-4 sm:p-5">
    {@render heading("Sizes", "Most common sizes in pixels")}
    {#if sizes.length}
      <ActivityComparison label="Most common sizes" rows={sizes} />
    {:else}
      <p class="text-muted-foreground py-4 text-sm">No request reported a size in this window.</p>
    {/if}
  </Card.Root>
{/snippet}

<div class="task-graphs space-y-4">
  <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
    {#each summary as metric (metric.label)}
      <Card.Root class="gap-0 p-3.5 sm:p-4">
        <div class="text-muted-foreground flex items-center gap-2 text-xs font-medium sm:text-sm">
          {#if metric.color}<span class="size-2 shrink-0 rounded-full" style:background={metric.color}></span>{/if}{metric.label}
        </div>
        <div class="mt-1 text-2xl font-semibold tracking-tight tabular-nums">{metric.value}</div>
        <div class="text-muted-foreground mt-0.5 text-xs">{metric.caption}</div>
      </Card.Root>
    {/each}
  </div>

  {#if showSizes}
    <div class="grid items-start gap-4 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
      <div class="grid gap-4">
        {@render outputCard()}
        {@render paceCard()}
      </div>
      <div class="grid gap-4">
        {#if showModelBreakdown}{@render modelCard()}{/if}
        {@render sizesCard()}
      </div>
    </div>
    {@render outcomesCard()}
  {:else}
    <div class="grid gap-4" class:xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]={showModelBreakdown}>
      {@render outputCard()}
      {#if showModelBreakdown}{@render modelCard()}{/if}
    </div>
    <div class="grid items-start gap-4 xl:grid-cols-2">
      {@render paceCard()}
      {@render outcomesCard()}
    </div>
  {/if}
</div>

<style>
  .task-graphs {
    --task-output: #20968e;
    --task-pace: #e4a449;
    --task-completed: #6082c6;
    --task-failed: #da645b;
    --task-cancelled: #94a3b8;
  }
  :global(.dark) .task-graphs {
    --task-output: #45b9ac;
    --task-pace: #efb860;
    --task-completed: #7ca1ee;
    --task-failed: #fb8579;
    --task-cancelled: #64748b;
  }
</style>
