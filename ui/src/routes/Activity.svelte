<script lang="ts">
  import { untrack } from "svelte";
  import type { ActivityLogEntry, ActivityStatsData } from "../lib/types";
  import { activityRevision, getActivity, getActivityStats, inflightRequestEntries, models } from "../stores/api";
  import { connectionState } from "../stores/theme";
  import { persistentStore } from "../stores/persistent";
  import {
    emptyActivityFilters,
    normalizeActivityFilters,
    type ActivityFilters,
  } from "../lib/activityFilters";
  import ActivityStats from "../components/ActivityStats.svelte";
  import ActivityTable from "../components/ActivityTable.svelte";

  const storedPageSize = persistentStore<number>("activity-page-size", 25);
  const storedFilters = persistentStore<ActivityFilters>(
    "activity-filters",
    emptyActivityFilters()
  );
  const storedStatsModel = persistentStore<string>("activity-stats-model", "");

  let rows = $state<ActivityLogEntry[]>([]);
  let stats = $state<ActivityStatsData | null>(null);
  let page = $state(1);
  let limit = $state($storedPageSize);
  let sort = $state("id");
  let order = $state<"asc" | "desc">("desc");
  let total = $state(0);
  let totalPages = $state(0);
  // svelte-ignore state_referenced_locally
  let filters = $state<ActivityFilters>(normalizeActivityFilters($storedFilters));
  // svelte-ignore state_referenced_locally
  let statsModel = $state<string>($storedStatsModel);
  let requestID = 0;
  let statsRequestID = 0;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let lastRefresh = 0;

  let modelOptions = $derived.by(() => {
    const ids = $models.map((m) => m.id);
    if (statsModel && !ids.includes(statsModel)) {
      return [statsModel, ...ids];
    }
    return ids;
  });

  async function refreshActivity() {
    if (refreshTimer !== null) {
      clearTimeout(refreshTimer);
      refreshTimer = null;
    }
    lastRefresh = Date.now();
    const id = ++requestID;
    const statsId = ++statsRequestID;
    const selectedModel = statsModel.trim() || undefined;
    try {
      const [activity, activityStats] = await Promise.all([
        getActivity({ page, limit, sort, order, filters }),
        // Stats use their own model selector rather than the table filters.
        getActivityStats(selectedModel),
      ]);
      if (id === requestID) {
        rows = activity.data;
        total = activity.total;
        totalPages = activity.total_pages;
      }
      if (statsId === statsRequestID) {
        stats = activityStats;
      }
    } catch (error) {
      console.error("Failed to refresh activity:", error);
    }
  }

  async function refreshStats() {
    const statsId = ++statsRequestID;
    const selectedModel = statsModel.trim() || undefined;
    try {
      const activityStats = await getActivityStats(selectedModel);
      if (statsId === statsRequestID) {
        stats = activityStats;
      }
    } catch (error) {
      console.error("Failed to refresh activity stats:", error);
    }
  }

  function setPage(nextPage: number) {
    page = nextPage;
  }

  function setPageSize(nextLimit: number) {
    limit = nextLimit;
    page = 1;
    storedPageSize.set(nextLimit);
  }

  function setSort(nextSort: string, nextOrder: "asc" | "desc") {
    sort = nextSort;
    order = nextOrder;
    page = 1;
  }

  function setFilters(nextFilters: ActivityFilters) {
    filters = nextFilters;
    page = 1;
    storedFilters.set(nextFilters);
  }

  function setStatsModel(nextModel: string) {
    statsModel = nextModel;
    storedStatsModel.set(nextModel);
    stats = null;
    statsRequestID++;
    if ($connectionState === "connected") {
      refreshStats();
    }
  }

  // scheduleRefresh throttles SSE-driven refreshes to one per second; a
  // user-driven refreshActivity cancels any pending timer.
  function scheduleRefresh() {
    if (refreshTimer !== null) return;
    const wait = Math.max(0, 1000 - (Date.now() - lastRefresh));
    refreshTimer = setTimeout(() => {
      refreshTimer = null;
      refreshActivity();
    }, wait);
  }

  // Refresh immediately on connect and when the user changes paging/sorting.
  $effect(() => {
    if ($connectionState !== "connected") return;
    page;
    limit;
    sort;
    order;
    filters;
    untrack(() => {
      refreshActivity();
    });
  });

  // New activity only changes what page 1 shows; skip SSE-driven refreshes
  // while browsing older pages. seenRevision keeps the effect's initial run
  // (and re-runs from other deps) from scheduling a redundant fetch.
  let seenRevision = $activityRevision;
  $effect(() => {
    if ($connectionState !== "connected") return;
    const revision = $activityRevision;
    untrack(() => {
      if (revision === seenRevision) return;
      seenRevision = revision;
      if (page === 1) scheduleRefresh();
    });
  });

  $effect(() => {
    return () => {
      if (refreshTimer !== null) clearTimeout(refreshTimer);
    };
  });
</script>

<div class="p-2">
  <div class="mt-4 mb-4">
    <div class="mb-2 flex justify-end">
      <select
        aria-label="Filter activity stats by model"
        class="border-border bg-card text-foreground rounded-md border px-2.5 py-1 text-sm"
        value={statsModel}
        onchange={(e) => setStatsModel((e.currentTarget as HTMLSelectElement).value)}
      >
        <option value="">All Models</option>
        {#each modelOptions as modelId (modelId)}
          <option value={modelId}>{modelId}</option>
        {/each}
      </select>
    </div>
    <ActivityStats {stats} />
  </div>

  <ActivityTable
    metrics={rows}
    inflightRequests={$inflightRequestEntries}
    storagePrefix="activity"
    showModelColumn={true}
    showPagination={true}
    {page}
    {limit}
    {total}
    totalPages={totalPages}
    onPageChange={setPage}
    onPageSizeChange={setPageSize}
    {sort}
    {order}
    onSortChange={setSort}
    {filters}
    onFiltersChange={setFilters}
    cardClass="min-h-[30rem] overflow-auto"
    emptyMessage="No activity recorded"
  />
</div>
