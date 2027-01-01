<script lang="ts">
  import { untrack } from "svelte";
  import type { ActivityLogEntry, InflightRequestEntry } from "../lib/types";
  import type { ActivityFilters } from "../lib/activityFilters";
  import type { Modality } from "../lib/modality";
  import { activityRevision, getActivity } from "../stores/api";
  import { connectionState } from "../stores/theme";
  import { persistentStore } from "../stores/persistent";
  import ActivityTable from "./ActivityTable.svelte";

  /** An activity table that loads its own rows. The modality must not change. */
  let { modality = null, tasks, modelScope, storagePrefix, pageSizeKey, defaultPageSize = 25, filters, onFiltersChange,
    inflightRequests, showInflight, showModelColumn, compact, title, cardClass, emptyMessage }: {
    modality?: Modality | null;
    tasks: string[];
    modelScope: string[];
    storagePrefix: string;
    pageSizeKey: string;
    defaultPageSize?: number;
    filters: ActivityFilters;
    onFiltersChange: (filters: ActivityFilters) => void;
    inflightRequests?: InflightRequestEntry[];
    showInflight?: boolean;
    showModelColumn?: boolean;
    compact?: boolean;
    title?: string;
    cardClass?: string;
    emptyMessage?: string;
  } = $props();

  // svelte-ignore state_referenced_locally
  const storedPageSize = persistentStore<number>(pageSizeKey, defaultPageSize);

  let rows = $state<ActivityLogEntry[]>([]);
  let total = $state(0);
  let totalPages = $state(0);
  let page = $state(1);
  let sort = $state("id");
  let order = $state<"asc" | "desc">("desc");
  let requestID = 0;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let lastRefresh = 0;

  function cancelScheduledRefresh() {
    if (refreshTimer !== null) clearTimeout(refreshTimer);
    refreshTimer = null;
  }

  async function refresh() {
    cancelScheduledRefresh();
    lastRefresh = Date.now();
    const id = ++requestID;
    try {
      const activity = await getActivity({ page, limit: $storedPageSize, sort, order, filters, modelScope, tasks });
      if (id !== requestID) return;
      rows = activity.data;
      total = activity.total;
      totalPages = activity.total_pages;
    } catch (error) {
      if (id === requestID) console.error("Failed to refresh activity:", error);
    }
  }

  // A different selection has different pages.
  const selection = $derived(JSON.stringify([modelScope, tasks, filters]));
  let seenSelection = untrack(() => selection);

  $effect(() => {
    if ($connectionState !== "connected") return;
    if (selection !== seenSelection) {
      seenSelection = selection;
      page = 1;
    }
    page;
    $storedPageSize;
    sort;
    order;
    untrack(refresh);
    return () => {
      requestID++;
      cancelScheduledRefresh();
    };
  });

  let seenRevision = $activityRevision;
  $effect(() => {
    if ($connectionState !== "connected") return;
    const revision = $activityRevision;
    untrack(() => {
      if (revision === seenRevision) return;
      seenRevision = revision;
      if (page !== 1 || refreshTimer !== null) return;
      refreshTimer = setTimeout(refresh, Math.max(0, 1000 - (Date.now() - lastRefresh)));
    });
  });
</script>

<ActivityTable
  metrics={rows}
  {modality}
  {inflightRequests}
  {storagePrefix}
  {showModelColumn}
  {showInflight}
  showPagination={true}
  {page}
  limit={$storedPageSize}
  {total}
  {totalPages}
  onPageChange={(next) => page = next}
  onPageSizeChange={(next) => {
    page = 1;
    storedPageSize.set(next);
  }}
  {sort}
  {order}
  onSortChange={(nextSort, nextOrder) => {
    sort = nextSort;
    order = nextOrder;
    page = 1;
  }}
  {filters}
  {onFiltersChange}
  {compact}
  {title}
  {cardClass}
  {emptyMessage}
/>
