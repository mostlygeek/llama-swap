<script lang="ts">
  import type { ActivityLogEntry, InflightRequestEntry, ReqRespCapture } from "../lib/types";
  import { cancelInflightRequest, deleteCapture, getCapture, uiConfig } from "../stores/api";
  import { persistentStore } from "../stores/persistent";
  import { flip } from "svelte/animate";
  import { tick } from "svelte";
  import { SvelteSet } from "svelte/reactivity";
  import CaptureDialog from "./CaptureDialog.svelte";
  import {
    type ColumnDef,
    type SortingState,
    type VisibilityState,
    getCoreRowModel,
    getSortedRowModel,
  } from "@tanstack/table-core";
  import {
    FlexRender,
    createSvelteTable,
    renderComponent,
  } from "$lib/components/ui/data-table/index.js";
  import * as Table from "$lib/components/ui/table/index.js";
  import * as Card from "$lib/components/ui/card/index.js";
  import * as DropdownMenu from "$lib/components/ui/dropdown-menu/index.js";
  import { Button } from "$lib/components/ui/button/index.js";
  import {
    Columns3,
    ChevronDown,
    ChevronLeft,
    ChevronRight,
    ChevronsLeft,
    ChevronsRight,
    ArrowUp,
    ArrowDown,
    ArrowUpDown,
    CircleX,
    Download,
    GripVertical,
    ListFilter,
    X,
  } from "@lucide/svelte";
  import FilterDrawer from "./activity-table/FilterDrawer.svelte";
  import { activeFilterCount, type ActivityFilters } from "../lib/activityFilters";
  import HeaderLabel from "./activity-table/HeaderLabel.svelte";
  import ViewCaptureButton from "./activity-table/ViewCaptureButton.svelte";
  import MetaCell from "./activity-table/MetaCell.svelte";
  import ModelLink from "./activity-table/ModelLink.svelte";
  import MiddleEllipsis from "./activity-table/MiddleEllipsis.svelte";
  import SourceCell from "./activity-table/SourceCell.svelte";
  import ExportDialog from "./activity-table/ExportDialog.svelte";
  import { formatOutput, formatResult, formatSeconds, formatSize, modalityColumns, taskResult, type Modality } from "../lib/modality";
  import { buildActivityMarkdown, formatDrafted, formatPerRound } from "../lib/activityExport";
  import { elementToPngBlob } from "../lib/tableImage";
  import { formatDuration, formatSpeed, formatRelativeTime } from "../lib/format";
  import { cancelLabel, formatBytes, jobStatus, liveElapsedMs, requestHeader, sessionID } from "../lib/inflight";
  import { mergeColumnVisibility } from "../lib/columnPrefs";

  interface Props {
    metrics: ActivityLogEntry[];
    inflightRequests?: InflightRequestEntry[];
    storagePrefix: string;
    /** Shows and remembers the columns that suit these rows. It must not change. */
    modality?: Modality | null;
    showModelColumn?: boolean;
    showSourceColumn?: boolean;
    showInflight?: boolean;
    showPagination?: boolean;
    page?: number;
    limit?: number;
    total?: number;
    totalPages?: number;
    onPageChange?: (page: number) => void;
    onPageSizeChange?: (limit: number) => void;
    sort?: string;
    order?: "asc" | "desc";
    onSortChange?: (sort: string, order: "asc" | "desc") => void;
    title?: string;
    compact?: boolean;
    emptyMessage?: string;
    cardClass?: string;
    filters?: ActivityFilters;
    onFiltersChange?: (filters: ActivityFilters) => void;
  }

  let {
    metrics,
    inflightRequests = [],
    storagePrefix,
    modality = null,
    showModelColumn = true,
    showSourceColumn = true,
    showInflight = true,
    showPagination = false,
    page = 1,
    limit = 25,
    total = metrics.length,
    totalPages = metrics.length > 0 ? 1 : 0,
    onPageChange,
    onPageSizeChange,
    sort,
    order = "desc",
    onSortChange,
    title,
    compact = false,
    emptyMessage = "No activity recorded",
    cardClass = "",
    filters,
    onFiltersChange,
  }: Props = $props();

  // The filter drawer only renders when the parent owns filter state.
  let filtersEnabled = $derived(!!filters && !!onFiltersChange);
  let filterCount = $derived(filters ? activeFilterCount(filters) : 0);

  interface ColMeta {
    id: string;
    label: string;
    defaultVisible: boolean;
  }

  // svelte-ignore state_referenced_locally
  const columnsPrefix = modality ? `${storagePrefix}-${modality}` : storagePrefix;

  function buildColumnMeta(withModel: boolean, withSource: boolean): ColMeta[] {
    const cols: ColMeta[] = [
      { id: "id", label: "ID", defaultVisible: true },
      { id: "time", label: "Time", defaultVisible: true },
    ];
    if (withSource) cols.push({ id: "src", label: "Source/Caller", defaultVisible: true });
    if (withModel) cols.push({ id: "model", label: "Model", defaultVisible: true });
    cols.push(
      { id: "task", label: "Task", defaultVisible: true },
      { id: "output", label: "Output", defaultVisible: true },
      { id: "task_status", label: "Outcome", defaultVisible: false },
      { id: "count", label: "Count", defaultVisible: false },
      { id: "seconds", label: "Length", defaultVisible: false },
      { id: "size", label: "Size", defaultVisible: false },
      { id: "steps", label: "Steps", defaultVisible: false },
      { id: "dimensions", label: "Dimensions", defaultVisible: false },
      { id: "req_path", label: "Path", defaultVisible: false },
      { id: "resp_status_code", label: "Status", defaultVisible: true },
      { id: "resp_content_type", label: "Content-Type", defaultVisible: false },
      { id: "cached", label: "Cached", defaultVisible: true },
      { id: "prompt", label: "Prompt", defaultVisible: true },
      { id: "generated", label: "Generated", defaultVisible: true },
      { id: "drafted", label: "Drafted", defaultVisible: false },
      { id: "draft_acc_per_round", label: "Accepted/Round", defaultVisible: false },
      { id: "draft_per_round", label: "Drafted/Round", defaultVisible: false },
      { id: "queue_ms", label: "Queue", defaultVisible: false },
      { id: "cache_restore_ms", label: "KV restore", defaultVisible: false },
      { id: "prompt_ms", label: "Prefill time", defaultVisible: false },
      { id: "decode_ms", label: "Decode time", defaultVisible: false },
      { id: "prompt_speed", label: "Prefill", defaultVisible: true },
      { id: "gen_speed", label: "Decode", defaultVisible: true },
      { id: "duration", label: "Duration", defaultVisible: true },
      { id: "capture", label: "Capture", defaultVisible: true },
      { id: "meta", label: "Meta", defaultVisible: false }
    );
    if (modality) {
      const visible = modalityColumns[modality];
      return cols.map((col) => ({ ...col, defaultVisible: visible.includes(col.id) }));
    }
    return cols;
  }

  let columnMeta = $derived(buildColumnMeta(showModelColumn, showSourceColumn));

  let columnLabelMap = $derived(
    Object.fromEntries(columnMeta.map((c) => [c.id, c.label])) as Record<string, string>
  );

  let defaultVisibility = $derived.by(() => {
    const v: VisibilityState = {};
    for (const c of columnMeta) v[c.id] = c.defaultVisible;
    return v;
  });

  // svelte-ignore state_referenced_locally
  const storedVisibility = persistentStore<VisibilityState>(
    `${columnsPrefix}-columns`,
    {}
  );

  // svelte-ignore state_referenced_locally
  // Merge over the defaults: keys missing from older saved settings must
  // keep their intended default, not fall through to TanStack's visible.
  let columnVisibility = $state<VisibilityState>(
    mergeColumnVisibility(defaultVisibility, $storedVisibility)
  );

  // svelte-ignore state_referenced_locally
  const storedColumnOrder = persistentStore<string[]>(`${columnsPrefix}-column-order`, []);

  let defaultColumnOrder = $derived(columnMeta.map((c) => c.id));

  // svelte-ignore state_referenced_locally
  let columnOrder = $state<string[]>(
    $storedColumnOrder.length > 0 ? $storedColumnOrder : defaultColumnOrder
  );

  // Reconcile stored order against the current column set: drop stale ids
  // and append any new ones so all columns are always represented.
  $effect(() => {
    const known = new Set(columnMeta.map((c) => c.id));
    const order = columnOrder;
    const hasStale = order.some((k) => !known.has(k));
    const missing = columnMeta.filter((c) => !order.includes(c.id)).map((c) => c.id);
    if (hasStale || missing.length > 0) {
      const cleaned = order.filter((k) => known.has(k));
      columnOrder = [...cleaned, ...missing];
      storedColumnOrder.set(columnOrder);
    }
  });

  // svelte-ignore state_referenced_locally
  const storedInflightOpen = persistentStore<boolean>(`${storagePrefix}-inflight-open`, true);

  // svelte-ignore state_referenced_locally
  const storedFilterOpen = persistentStore<boolean>(`${storagePrefix}-filter-open`, false);

  function buildInflightColumnMeta(withModel: boolean): ColMeta[] {
    const cols: ColMeta[] = [
      { id: "cancel", label: "Cancel", defaultVisible: true },
      { id: "elapsed", label: "Elapsed", defaultVisible: true },
    ];
    if (withModel) cols.push({ id: "model", label: "Model", defaultVisible: true });
    cols.push(
      { id: "request", label: "Request", defaultVisible: true },
      { id: "identity", label: "Address", defaultVisible: true },
      { id: "user_agent", label: "User Agent", defaultVisible: true },
      { id: "session_id", label: "Session ID", defaultVisible: true },
      { id: "bytes_received", label: "Bytes Received", defaultVisible: true }
    );
    return cols;
  }

  let inflightColumnMeta = $derived(buildInflightColumnMeta(showModelColumn));
  let inflightColumnLabelMap = $derived(
    Object.fromEntries(inflightColumnMeta.map((column) => [column.id, column.label])) as Record<string, string>
  );
  let inflightDefaultVisibility = $derived.by(() => {
    const visibility: VisibilityState = {};
    for (const column of inflightColumnMeta) visibility[column.id] = column.defaultVisible;
    return visibility;
  });

  // svelte-ignore state_referenced_locally
  const storedInflightVisibility = persistentStore<VisibilityState>(
    `${storagePrefix}-inflight-columns`,
    {}
  );
  // svelte-ignore state_referenced_locally
  let inflightColumnVisibility = $state<VisibilityState>(
    mergeColumnVisibility(inflightDefaultVisibility, $storedInflightVisibility)
  );
  // svelte-ignore state_referenced_locally
  const storedInflightColumnOrder = persistentStore<string[]>(
    `${storagePrefix}-inflight-column-order`,
    []
  );
  let inflightDefaultColumnOrder = $derived(inflightColumnMeta.map((column) => column.id));
  // svelte-ignore state_referenced_locally
  let inflightColumnOrder = $state<string[]>(
    $storedInflightColumnOrder.length > 0
      ? $storedInflightColumnOrder
      : inflightDefaultColumnOrder
  );
  let visibleInflightColumns = $derived(
    inflightColumnOrder.filter((id) => inflightColumnVisibility[id] !== false)
  );

  $effect(() => {
    const known = new Set(inflightColumnMeta.map((column) => column.id));
    const hasStale = inflightColumnOrder.some((id) => !known.has(id));
    const missing = inflightColumnMeta
      .filter((column) => !inflightColumnOrder.includes(column.id))
      .map((column) => column.id);
    if (hasStale || missing.length > 0) {
      inflightColumnOrder = [
        ...inflightColumnOrder.filter((id) => known.has(id)),
        ...missing,
      ];
      storedInflightColumnOrder.set(inflightColumnOrder);
    }
  });

  // When onSortChange is provided the table sorts on the server: the sort
  // state is driven by the sort/order props and toggles are forwarded to the
  // parent. Otherwise it falls back to client-side sorting of the current page.
  let localSorting = $state<SortingState>([]);
  let sorting = $derived<SortingState>(
    onSortChange ? (sort ? [{ id: sort, desc: order === "desc" }] : []) : localSorting
  );
  let inflightOpen = $state($storedInflightOpen);
  let filterOpen = $state($storedFilterOpen);

  let selectedCapture = $state<ReqRespCapture | null>(null);
  let selectedActivity = $state<ActivityLogEntry | null>(null);
  let dialogOpen = $state(false);
  let exportOpen = $state(false);
  let exportMarkdown = $state("");
  let tableEl = $state<HTMLTableElement | null>(null);
  let loadingCaptureId = $state<number | null>(null);
  let cancelingInflightIds = $state<string[]>([]);
  let inflightNowMs = $state(performance.now());

  // Only run the clock while the in-flight card is open.
  $effect(() => {
    if (!inflightOpen || inflightRequests.length === 0) return;

    // Refresh synchronously when the first request appears so the initial
    // render does not use the timestamp from when this component mounted.
    let last = performance.now();
    inflightNowMs = performance.now();

    // Throttle to 125ms; the elapsed time doesn't need updating every frame.
    let frame = 0;
    const tick = () => {
      const now = performance.now();
      if (now - last >= 125) {
        last = now;
        inflightNowMs = now;
      }
      frame = requestAnimationFrame(tick);
    };
    frame = requestAnimationFrame(tick);

    return () => cancelAnimationFrame(frame);
  });

  async function viewCapture(entry: ActivityLogEntry) {
    if (!entry.capture_id) return;
    loadingCaptureId = entry.id;
    const capture = await getCapture(entry.capture_id);
    loadingCaptureId = null;
    if (!capture) {
      // Pruned, or deleted from another tab since this row was fetched.
      deletedCaptureIds.add(entry.capture_id);
      return;
    }
    // The dialog's Summary tab reads the activity record; keep the row that was
    // clicked rather than re-looking it up, since rows refresh underneath.
    selectedActivity = entry;
    selectedCapture = capture;
    dialogOpen = true;
  }

  // Rows come from the parent and refresh on their own schedule, so hide a
  // deleted capture's View button here until the next refresh drops it.
  const deletedCaptureIds = new SvelteSet<string>();

  async function deleteSelectedCapture() {
    const id = selectedActivity?.capture_id;
    if (!id) return;
    await deleteCapture(id);
    deletedCaptureIds.add(id);
    // The user may have closed this dialog and opened another capture while
    // the delete was in flight.
    if (selectedActivity?.capture_id === id) closeDialog();
  }

  function closeDialog() {
    dialogOpen = false;
    selectedCapture = null;
    selectedActivity = null;
  }

  // Built on demand rather than in a $derived: the source only matters while
  // the dialog is open, and activity refreshes land every second.
  function openExport() {
    exportMarkdown = buildActivityMarkdown(
      table.getRowModel().rows.map((row) => row.original),
      exportColumns
    );
    exportOpen = true;
  }

  function closeExport() {
    exportOpen = false;
    exportMarkdown = "";
  }

  // Rasterize the table for the Screenshot tab. Meta and Capture must never
  // appear in an export: Capture is a button that fetches a body on click, and
  // Meta is free-form and unbounded. Both are temporarily hidden (if currently
  // visible) so the raster omits those columns, then restored afterwards.
  async function captureScreenshot(): Promise<Blob> {
    if (!tableEl) throw new Error("No table to export");
    const restore: string[] = [];
    for (const id of ["meta", "capture"]) {
      const column = table.getColumn(id);
      if (column?.getIsVisible()) {
        column.toggleVisibility(false);
        restore.push(id);
      }
    }
    // Let Svelte render the hidden columns out of the DOM before rasterizing.
    await tick();
    try {
      return await elementToPngBlob(tableEl);
    } finally {
      // Restore on failure too, or a rejected capture leaves the columns hidden.
      for (const id of restore) table.getColumn(id)?.toggleVisibility(true);
    }
  }

  function setInflightOpen(open: boolean) {
    inflightOpen = open;
    storedInflightOpen.set(open);
  }

  function setFilterOpen(open: boolean) {
    filterOpen = open;
    storedFilterOpen.set(open);
  }

  async function cancelInflight(id: string) {
    if (cancelingInflightIds.includes(id)) return;
    cancelingInflightIds = [...cancelingInflightIds, id];
    try {
      await cancelInflightRequest(id);
    } finally {
      cancelingInflightIds = cancelingInflightIds.filter((current) => current !== id);
    }
  }

  function buildColumns(withModel: boolean, withSource: boolean): ColumnDef<ActivityLogEntry>[] {
    const cols: ColumnDef<ActivityLogEntry>[] = [
      {
        id: "id",
        accessorKey: "id",
        header: "ID",
        cell: ({ row }) => String(row.original.id),
      },
      {
        id: "time",
        accessorKey: "timestamp",
        header: "Time",
        cell: ({ row }) => formatRelativeTime(row.original.timestamp),
      },
    ];

    if (withSource) {
      cols.push({
        id: "src",
        accessorKey: "src",
        header: "Source/Caller",
        cell: ({ row }) => renderComponent(SourceCell, { source: row.original.src }),
      });
    }

    if (withModel) {
      cols.push({
        id: "model",
        accessorKey: "model",
        header: "Model",
        cell: ({ row }) =>
          renderComponent(ModelLink, { model: row.original.model, peerID: row.original.peer_id }),
      });
    }

    cols.push(
      {
        id: "task",
        accessorKey: "task",
        header: "Task",
        cell: ({ row }) => row.original.task || "-",
      },
      {
        id: "output",
        header: () => renderComponent(HeaderLabel, { label: "Output", tooltip: "what a task other than text made" }),
        enableSorting: false,
        cell: ({ row }) => formatOutput(row.original),
      },
      {
        id: "task_status",
        accessorKey: "task_status",
        header: () => renderComponent(HeaderLabel, { label: "Outcome", tooltip: "how the task ended, which for a background job is not its HTTP status" }),
        cell: ({ row }) => row.original.task_status || "-",
      },
      {
        id: "count",
        accessorFn: (row) => taskResult(row, "count") ?? 0,
        header: () => renderComponent(HeaderLabel, { label: "Count", tooltip: "images or embeddings made" }),
        cell: ({ row }) => formatResult(row.original, "count"),
      },
      {
        id: "seconds",
        accessorFn: (row) => taskResult(row, "seconds") ?? 0,
        header: () => renderComponent(HeaderLabel, { label: "Length", tooltip: "length of the video" }),
        cell: ({ row }) => formatSeconds(row.original),
      },
      {
        id: "size",
        accessorFn: (row) => (taskResult(row, "width") ?? 0) * (taskResult(row, "height") ?? 0),
        header: "Size",
        cell: ({ row }) => formatSize(row.original),
      },
      {
        id: "steps",
        accessorFn: (row) => taskResult(row, "steps") ?? 0,
        header: () => renderComponent(HeaderLabel, { label: "Steps", tooltip: "sampling steps, if the server reports them" }),
        cell: ({ row }) => formatResult(row.original, "steps"),
      },
      {
        id: "dimensions",
        accessorFn: (row) => taskResult(row, "dimensions") ?? 0,
        header: () => renderComponent(HeaderLabel, { label: "Dimensions", tooltip: "length of each embedding" }),
        cell: ({ row }) => formatResult(row.original, "dimensions"),
      },
      {
        id: "req_path",
        accessorKey: "req_path",
        header: "Path",
        cell: ({ row }) => row.original.req_path || "-",
      },
      {
        id: "resp_status_code",
        accessorKey: "resp_status_code",
        header: "Status",
        cell: ({ row }) => String(row.original.resp_status_code || "-"),
      },
      {
        id: "resp_content_type",
        accessorKey: "resp_content_type",
        header: "Content-Type",
        cell: ({ row }) => row.original.resp_content_type || "-",
      },
      {
        id: "cached",
        accessorFn: (row) => row.tokens.cache_tokens,
        header: () => renderComponent(HeaderLabel, { label: "Cached", tooltip: "prompt tokens from cache" }),
        cell: ({ row }) =>
          row.original.tokens.cache_tokens > 0
            ? row.original.tokens.cache_tokens.toLocaleString()
            : "-",
      },
      {
        id: "prompt",
        accessorFn: (row) => row.tokens.input_tokens,
        header: () => renderComponent(HeaderLabel, { label: "Prompt", tooltip: "whole prompt, cached tokens included" }),
        cell: ({ row }) => row.original.tokens.input_tokens.toLocaleString(),
      },
      {
        id: "generated",
        accessorFn: (row) => row.tokens.output_tokens,
        header: "Generated",
        cell: ({ row }) => row.original.tokens.output_tokens.toLocaleString(),
      },
      {
        id: "drafted",
        accessorFn: (row) => row.tokens.draft_tokens,
        header: () => renderComponent(HeaderLabel, { label: "Drafted", tooltip: "acceptance rate (accepted/drafted)" }),
        cell: ({ row }) =>
          formatDrafted(row.original.tokens.draft_tokens, row.original.tokens.draft_acc_tokens),
      },
      {
        id: "draft_acc_per_round",
        accessorFn: (row) =>
          row.tokens.draft_rounds > 0
            ? row.tokens.draft_acc_tokens / row.tokens.draft_rounds
            : -1,
        header: () =>
          renderComponent(HeaderLabel, {
            label: "Accepted/Round",
            tooltip:
              "accepted draft tokens per speculative decoding round (only servers that report rounds fill this)",
          }),
        cell: ({ row }) =>
          formatPerRound(row.original.tokens.draft_acc_tokens, row.original.tokens.draft_rounds),
      },
      {
        id: "draft_per_round",
        accessorFn: (row) =>
          row.tokens.draft_rounds > 0 ? row.tokens.draft_tokens / row.tokens.draft_rounds : -1,
        header: () =>
          renderComponent(HeaderLabel, {
            label: "Drafted/Round",
            tooltip:
              "drafted tokens per speculative decoding round (only servers that report rounds fill this)",
          }),
        cell: ({ row }) =>
          formatPerRound(row.original.tokens.draft_tokens, row.original.tokens.draft_rounds),
      },
      {
        id: "queue_ms",
        accessorKey: "tokens.queue_ms",
        header: () =>
          renderComponent(HeaderLabel, {
            label: "Queue",
            tooltip: "time the request waited in the server queue before processing (only gufo reports this)",
          }),
        cell: ({ row }) =>
          row.original.tokens.queue_ms < 0
            ? "-"
            : formatDuration(row.original.tokens.queue_ms, { subSecondMs: true }),
      },
      {
        id: "cache_restore_ms",
        accessorKey: "tokens.cache_restore_ms",
        header: () =>
          renderComponent(HeaderLabel, {
            label: "KV restore",
            tooltip: "KV-cache state restored before prefill (only gufo reports this)",
          }),
        cell: ({ row }) =>
          row.original.tokens.cache_restore_ms < 0
            ? "-"
            : formatDuration(row.original.tokens.cache_restore_ms, { subSecondMs: true }),
      },
      {
        id: "prompt_ms",
        accessorKey: "tokens.prompt_ms",
        header: () =>
          renderComponent(HeaderLabel, {
            label: "Prefill time",
            tooltip: "server-reported prefill duration (only servers that report phase timings fill this)",
          }),
        cell: ({ row }) =>
          row.original.tokens.prompt_ms < 0
            ? "-"
            : formatDuration(row.original.tokens.prompt_ms),
      },
      {
        id: "decode_ms",
        accessorKey: "tokens.decode_ms",
        header: () =>
          renderComponent(HeaderLabel, {
            label: "Decode time",
            tooltip: "server-reported decode duration (only servers that report phase timings fill this)",
          }),
        cell: ({ row }) =>
          row.original.tokens.decode_ms < 0
            ? "-"
            : formatDuration(row.original.tokens.decode_ms),
      },
      {
        id: "prompt_speed",
        accessorFn: (row) => row.tokens.prompt_per_second,
        header: "Prefill",
        cell: ({ row }) => formatSpeed(row.original.tokens.prompt_per_second),
      },
      {
        id: "gen_speed",
        accessorFn: (row) => row.tokens.tokens_per_second,
        header: "Decode",
        cell: ({ row }) => formatSpeed(row.original.tokens.tokens_per_second),
      },
      {
        id: "duration",
        accessorKey: "duration_ms",
        header: "Duration",
        cell: ({ row }) => formatDuration(row.original.duration_ms),
      },
      {
        id: "capture",
        header: "Capture",
        enableSorting: false,
        cell: ({ row }) =>
          renderComponent(ViewCaptureButton, {
            hasCapture:
              row.original.has_capture &&
              !deletedCaptureIds.has(row.original.capture_id ?? ""),
            loading: loadingCaptureId === row.original.id,
            onclick: () => viewCapture(row.original),
          }),
      },
      {
        id: "meta",
        header: "Meta",
        enableSorting: false,
        cell: ({ row }) =>
          renderComponent(MetaCell, { metadata: row.original.metadata }),
      }
    );
    return cols;
  }

  let columns = $derived(buildColumns(showModelColumn, showSourceColumn));

  const table = createSvelteTable({
    get data() {
      return metrics;
    },
    get columns() {
      return columns;
    },
    state: {
      get columnVisibility() {
        return columnVisibility;
      },
      get sorting() {
        return sorting;
      },
      get columnOrder() {
        return columnOrder;
      },
    },
    // svelte-ignore state_referenced_locally
    manualSorting: !!onSortChange,
    onSortingChange: (updater) => {
      const next = typeof updater === "function" ? updater(sorting) : updater;
      if (onSortChange) {
        const first = next[0];
        onSortChange(first?.id ?? "", first?.desc === false ? "asc" : "desc");
      } else {
        localSorting = next;
      }
    },
    onColumnOrderChange: (updater) => {
      columnOrder =
        typeof updater === "function" ? updater(columnOrder) : updater;
      storedColumnOrder.set(columnOrder);
    },
    onColumnVisibilityChange: (updater) => {
      columnVisibility =
        typeof updater === "function" ? updater(columnVisibility) : updater;
      storedVisibility.set(columnVisibility);
    },
    getCoreRowModel: getCoreRowModel(),
    getSortedRowModel: getSortedRowModel(),
  });

  // Precomputed (rather than filtered inline in the template) because the
  // animate:flip element must be the sole child of the each block.
  let menuColumnIds = $derived(
    columnOrder.filter((id) => table.getColumn(id)?.getCanHide() ?? false)
  );

  // Mirrors what is on screen (order and visibility), minus Capture and Meta:
  // Capture is a button that fetches a body on click (no text form), and Meta
  // is free-form and unbounded, so neither has a sensible markdown form.
  let exportColumns = $derived(
    table
      .getVisibleLeafColumns()
      .filter((column) => column.id !== "capture" && column.id !== "meta")
      .map((column) => ({ id: column.id, label: columnLabelMap[column.id] ?? column.id }))
  );

  // The header sticks to the top of the scrolling table container. It needs an
  // opaque background so rows pass underneath, and the bottom rule is drawn as
  // an inset shadow because a collapsed table border does not paint reliably on
  // a sticky cell.
  let thClass = $derived(
    (compact ? "px-2 py-2 h-9" : "px-3 py-3 h-12") +
      " bg-card sticky top-0 z-10 shadow-[inset_0_-1px_0_var(--border)]"
  );
  let tdClass = $derived(compact ? "px-2 py-2" : "px-3 py-4");
  let inflightThClass = $derived(compact ? "h-7 px-2 py-1" : "h-8 px-3 py-1.5");
  let inflightTdClass = $derived(compact ? "px-2 py-1" : "px-3 py-1.5");
  let visibleColumnCount = $derived(table.getVisibleLeafColumns().length);
  let pageCount = $derived(Math.max(totalPages, 1));
  let visiblePages = $derived.by(() => {
    const maxButtons = 7;
    const count = pageCount;
    const current = Math.min(Math.max(page, 1), count);
    const half = Math.floor(maxButtons / 2);
    let start = Math.max(1, current - half);
    let end = Math.min(count, start + maxButtons - 1);
    start = Math.max(1, end - maxButtons + 1);
    return Array.from({ length: end - start + 1 }, (_, i) => start + i);
  });

  let exportFileName = $derived(
    "llama-swap-" + (title ? slugify(title) : "activity")
  );

  function slugify(value: string): string {
    return (
      value
        .toLowerCase()
        .replace(/[^a-z0-9]+/g, "-")
        .replace(/^-+|-+$/g, "") || "activity"
    );
  }

  function setServerPage(nextPage: number) {
    const clamped = Math.min(Math.max(nextPage, 1), pageCount);
    if (clamped !== page) onPageChange?.(clamped);
  }

  function setServerPageSize(nextLimit: number) {
    onPageSizeChange?.(nextLimit);
  }

  function sortIcon(state: false | "asc" | "desc") {
    if (state === "asc") return ArrowUp;
    if (state === "desc") return ArrowDown;
    return ArrowUpDown;
  }

  // A hovered row only yields once the pointer passes its midpoint in the
  // direction of travel. Without that hysteresis the swap fires as soon as
  // the pointer touches the neighbour and the rows oscillate.
  //
  // The midpoint comes from offsetTop/offsetHeight rather than
  // getBoundingClientRect() because the rect includes the in-flight
  // animate:flip transform: hit-testing a row that is still sliding compares
  // against a position that no longer matches where it will settle.
  function crossedMidpoint(e: DragEvent, movingDown: boolean): boolean {
    const el = e.currentTarget as HTMLElement | null;
    const parent = el?.offsetParent as HTMLElement | null;
    if (!el || !parent) return true;
    const top = parent.getBoundingClientRect().top - parent.scrollTop + el.offsetTop;
    const midpoint = top + el.offsetHeight / 2;
    return movingDown ? e.clientY > midpoint : e.clientY < midpoint;
  }

  let dragColId: string | null = $state(null);

  function handleColDragStart(e: DragEvent, colId: string) {
    dragColId = colId;
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", colId);
    }
  }

  // Reorders columnOrder live as the drag crosses other rows, so the
  // animate:flip on each row animates the columns sliding out of the way
  // and the menu's order always matches what onColumnOrderChange applies
  // to the table.
  function handleColDragOver(e: DragEvent, colId: string) {
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
    if (!dragColId || dragColId === colId) return;
    const order = [...columnOrder];
    const fromIndex = order.indexOf(dragColId);
    const toIndex = order.indexOf(colId);
    if (fromIndex === -1 || toIndex === -1 || fromIndex === toIndex) return;
    if (!crossedMidpoint(e, toIndex > fromIndex)) return;
    order.splice(fromIndex, 1);
    order.splice(toIndex, 0, dragColId);
    columnOrder = order;
  }

  function handleColDrop(e: DragEvent) {
    e.preventDefault();
    dragColId = null;
    storedColumnOrder.set(columnOrder);
  }

  function handleColDragEnd() {
    dragColId = null;
    storedColumnOrder.set(columnOrder);
  }

  function formatInflightElapsed(request: InflightRequestEntry, nowMs: number): string {
    return `${(liveElapsedMs(request.elapsed_ms, request.client_received_at_ms, nowMs) / 1000).toFixed(2)}s`;
  }

  function toggleInflightColumn(id: string, visible: boolean) {
    inflightColumnVisibility = { ...inflightColumnVisibility, [id]: visible };
    storedInflightVisibility.set(inflightColumnVisibility);
  }

  let inflightDragColId: string | null = $state(null);

  function handleInflightColDragStart(e: DragEvent, id: string) {
    inflightDragColId = id;
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = "move";
      e.dataTransfer.setData("text/plain", id);
    }
  }

  function handleInflightColDragOver(e: DragEvent, id: string) {
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
    if (!inflightDragColId || inflightDragColId === id) return;
    const next = [...inflightColumnOrder];
    const from = next.indexOf(inflightDragColId);
    const to = next.indexOf(id);
    if (from === -1 || to === -1 || from === to) return;
    if (!crossedMidpoint(e, to > from)) return;
    next.splice(from, 1);
    next.splice(to, 0, inflightDragColId);
    inflightColumnOrder = next;
  }

  function handleInflightColDrop(e: DragEvent) {
    e.preventDefault();
    inflightDragColId = null;
    storedInflightColumnOrder.set(inflightColumnOrder);
  }

  function clearInflightColumnDrag() {
    inflightDragColId = null;
    storedInflightColumnOrder.set(inflightColumnOrder);
  }
</script>

{#if showInflight}
<Card.Root class="relative p-3">
  <div class="flex items-center gap-2 pr-16 text-sm">
    <span class="text-muted-foreground text-xs uppercase tracking-wider">In-flight Requests</span>
    <span>
      <span class="font-semibold">{inflightRequests.length}</span> active
    </span>
  </div>

  <div class="absolute right-2 top-2 flex items-center gap-1">
    <DropdownMenu.Root>
      <DropdownMenu.Trigger
        class="text-muted-foreground hover:bg-muted inline-flex size-6 items-center justify-center rounded-full"
        title="Select in-flight columns"
      >
        <Columns3 class="size-4" />
      </DropdownMenu.Trigger>
      <DropdownMenu.Content align="end" class="min-w-[18rem] max-h-[60vh] overflow-y-auto p-0">
        <DropdownMenu.Label class="text-muted-foreground border-b px-3 py-2 text-xs font-medium uppercase tracking-wider">
          Columns <span class="text-[10px] normal-case tracking-normal">(drag to reorder)</span>
        </DropdownMenu.Label>
        {#each inflightColumnOrder as columnId (columnId)}
          <div
            animate:flip={{ duration: 200 }}
            draggable="true"
            role="button"
            tabindex="-1"
            aria-label="Drag to reorder {inflightColumnLabelMap[columnId] ?? columnId}"
            ondragstart={(event) => handleInflightColDragStart(event, columnId)}
            ondragover={(event) => handleInflightColDragOver(event, columnId)}
            ondrop={handleInflightColDrop}
            ondragend={clearInflightColumnDrag}
            class={inflightDragColId === columnId ? "opacity-40" : ""}
          >
            <DropdownMenu.CheckboxItem
              checked={inflightColumnVisibility[columnId] !== false}
              onCheckedChange={(visible) => toggleInflightColumn(columnId, !!visible)}
              closeOnSelect={false}
            >
              <GripVertical class="text-muted-foreground/50 size-4 cursor-grab active:cursor-grabbing" />
              <span class="flex-1">{inflightColumnLabelMap[columnId] ?? columnId}</span>
            </DropdownMenu.CheckboxItem>
          </div>
        {/each}
      </DropdownMenu.Content>
    </DropdownMenu.Root>

    <Button
      variant="ghost"
      size="icon-xs"
      class="text-muted-foreground rounded-full"
      onclick={() => setInflightOpen(!inflightOpen)}
      title={inflightOpen ? "Hide in-flight requests" : "Show in-flight requests"}
    >
      {#if inflightOpen}
        <X />
      {:else}
        <ChevronDown />
      {/if}
    </Button>
  </div>

  {#if inflightOpen}
    <div class="mt-2 overflow-x-auto">
      <Table.Root class="min-w-full">
        <Table.Header>
          <Table.Row>
            {#each visibleInflightColumns as columnId (columnId)}
              <Table.Head class={inflightThClass}>{inflightColumnLabelMap[columnId] ?? columnId}</Table.Head>
            {/each}
          </Table.Row>
        </Table.Header>
        <Table.Body>
          {#each inflightRequests as request (request.id)}
            <Table.Row>
              {#each visibleInflightColumns as columnId (columnId)}
                <Table.Cell class={inflightTdClass}>
                  {#if columnId === "cancel"}
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      class="text-muted-foreground hover:text-destructive size-6"
                      onclick={() => cancelInflight(request.id)}
                      disabled={cancelingInflightIds.includes(request.id)}
                      title={cancelLabel(request.job)}
                      aria-label={cancelLabel(request.job)}
                    >
                      <CircleX class="size-4" />
                    </Button>
                  {:else if columnId === "elapsed"}
                    <span class="font-mono text-xs tabular-nums">
                      {formatInflightElapsed(request, inflightNowMs)}
                    </span>
                  {:else if columnId === "model"}
                    <MiddleEllipsis value={request.model} tailLength={10} className="max-w-[14rem]" />
                  {:else if columnId === "request"}
                    {@const requestLabel = `${request.method || "-"} ${request.req_path || "-"}`}
                    <div class="flex items-center gap-2">
                      <MiddleEllipsis value={requestLabel} tailLength={14} className="max-w-[20rem] font-mono text-xs" />
                      {#if request.job}
                        <span
                          class="bg-muted text-muted-foreground rounded-full px-2 py-0.5 text-xs whitespace-nowrap tabular-nums"
                          title="Background job {request.job.id}"
                        >
                          {jobStatus(request.job)}
                        </span>
                      {/if}
                    </div>
                  {:else if columnId === "identity"}
                    <MiddleEllipsis value={request.remote_ip} tailLength={8} className="max-w-[12rem] font-mono text-xs" />
                  {:else if columnId === "user_agent"}
                    {@const userAgent = requestHeader(request.req_headers, "User-Agent")}
                    <MiddleEllipsis value={userAgent} tailLength={18} className="max-w-[20rem] text-xs" />
                  {:else if columnId === "session_id"}
                    {@const session = sessionID(request.req_headers, $uiConfig.activity.session_id)}
                    <MiddleEllipsis value={session} tailLength={8} className="max-w-[14rem] font-mono text-xs" />
                  {:else if columnId === "bytes_received"}
                    <span class="font-mono text-xs tabular-nums">{formatBytes(request.resp_bytes)}</span>
                  {/if}
                </Table.Cell>
              {/each}
            </Table.Row>
          {:else}
            <Table.Row>
              <Table.Cell colspan={Math.max(visibleInflightColumns.length, 1)} class="text-muted-foreground py-4 text-center text-sm">
                No in-flight requests
              </Table.Cell>
            </Table.Row>
          {/each}
        </Table.Body>
      </Table.Root>
    </div>
  {/if}
</Card.Root>
{/if}

<Card.Root class="mt-3 shrink-0 gap-0 overflow-hidden py-0 {cardClass}">
  <Card.Header class="flex items-center justify-between border-b px-4 py-2">
    <div class="flex items-center gap-2">
      {#if title}
        <Card.Title class="text-sm font-semibold">
          {title}
          <span class="text-muted-foreground text-xs font-normal">({total})</span>
        </Card.Title>
      {/if}
    </div>
    <div class="flex items-center gap-2">
      <button
        type="button"
        class="hover:bg-muted inline-flex size-7 items-center justify-center rounded-[min(var(--radius-md),12px)]"
        title="Export as markdown"
        onclick={openExport}
      >
        <Download class="size-4" />
      </button>
      {#if filtersEnabled}
        <button
          type="button"
          class="hover:bg-muted relative inline-flex size-7 items-center justify-center rounded-[min(var(--radius-md),12px)] {filterOpen
            ? 'bg-muted'
            : ''}"
          title={filterOpen ? "Hide filters" : "Show filters"}
          aria-expanded={filterOpen}
          onclick={() => setFilterOpen(!filterOpen)}
        >
          <ListFilter class="size-4" />
          {#if filterCount > 0}
            <span
              class="bg-primary absolute -right-0.5 -top-0.5 size-2 rounded-full"
              aria-hidden="true"
            ></span>
          {/if}
        </button>
      {/if}
      <DropdownMenu.Root>
        <DropdownMenu.Trigger
          class="hover:bg-muted inline-flex size-7 items-center justify-center rounded-[min(var(--radius-md),12px)]"
          title="Select columns"
        >
          <Columns3 class="size-4" />
        </DropdownMenu.Trigger>
        <DropdownMenu.Content align="end" class="min-w-[18rem] max-h-[60vh] overflow-y-auto p-0">
          <DropdownMenu.Label class="text-muted-foreground border-b px-3 py-2 text-xs font-medium uppercase tracking-wider">
            Columns <span class="text-[10px] normal-case tracking-normal">(drag to reorder)</span>
          </DropdownMenu.Label>
          {#each menuColumnIds as columnId (columnId)}
            {@const column = table.getColumn(columnId)}
            <div
              animate:flip={{ duration: 200 }}
              draggable="true"
              role="button"
              tabindex="-1"
              aria-label="Drag to reorder {columnLabelMap[columnId] ?? columnId}"
              ondragstart={(e) => handleColDragStart(e, columnId)}
              ondragover={(e) => handleColDragOver(e, columnId)}
              ondrop={handleColDrop}
              ondragend={handleColDragEnd}
              class={dragColId === columnId ? "opacity-40" : ""}
            >
              <DropdownMenu.CheckboxItem
                checked={column?.getIsVisible() ?? false}
                onCheckedChange={(v) => column?.toggleVisibility(!!v)}
                closeOnSelect={false}
              >
                <GripVertical class="text-muted-foreground/50 size-4 cursor-grab active:cursor-grabbing" />
                <span class="flex-1">{columnLabelMap[columnId] ?? columnId}</span>
              </DropdownMenu.CheckboxItem>
            </div>
          {/each}
        </DropdownMenu.Content>
      </DropdownMenu.Root>
    </div>
  </Card.Header>
  {#if filtersEnabled && filterOpen && filters && onFiltersChange}
    <FilterDrawer
      {filters}
      onchange={onFiltersChange}
      showRows={showPagination}
      {limit}
      onLimitChange={setServerPageSize}
    />
  {/if}
  <!--
    Table.Root always wraps the table in an overflow-x-auto div, and CSS
    promotes that box's overflow-y to auto as well, making it the sticky
    header's scrollport. Bounding its height here is what turns it into a real
    scrolling box so `sticky top-0` on the header has something to stick to.
    Horizontal scrolling stays on that same wrapper, so Card.Content does not
    need its own overflow. Override the bound per call site by setting
    --activity-table-max-h (e.g. cardClass="[--activity-table-max-h:70vh]").
  -->
  <Card.Content
    class="p-0 [&>[data-slot=table-container]]:max-h-[var(--activity-table-max-h,60vh)] [&>[data-slot=table-container]]:overflow-y-auto"
  >
    <Table.Root bind:ref={tableEl} class="min-w-full">
      <Table.Header>
        {#each table.getHeaderGroups() as headerGroup (headerGroup.id)}
          <Table.Row>
            {#each headerGroup.headers as header (header.id)}
              <Table.Head class={thClass} colspan={header.colSpan}>
                {#if !header.isPlaceholder}
                  {#if header.column.getCanSort()}
                    {@const sorted = header.column.getIsSorted()}
                    {@const Icon = sortIcon(sorted)}
                    <button
                      type="button"
                      class="text-muted-foreground hover:text-foreground -mx-1 inline-flex items-center gap-1 text-left"
                      onclick={() => header.column.toggleSorting(sorted === "asc")}
                    >
                      <FlexRender content={header.column.columnDef.header} context={header.getContext()} />
                      <Icon class={`size-3 ${sorted ? "text-foreground" : "opacity-50"}`} />
                    </button>
                  {:else}
                    <FlexRender content={header.column.columnDef.header} context={header.getContext()} />
                  {/if}
                {/if}
              </Table.Head>
            {/each}
          </Table.Row>
        {/each}
      </Table.Header>
      <Table.Body>
        {#each table.getRowModel().rows as row (row.id)}
          <Table.Row>
            {#each row.getVisibleCells() as cell (cell.id)}
              <Table.Cell class={tdClass}>
                <FlexRender content={cell.column.columnDef.cell} context={cell.getContext()} />
              </Table.Cell>
            {/each}
          </Table.Row>
        {/each}
        {#if table.getRowModel().rows.length === 0}
          <Table.Row>
            <Table.Cell colspan={visibleColumnCount} class="text-muted-foreground py-6 text-center text-sm">
              {emptyMessage}
            </Table.Cell>
          </Table.Row>
        {/if}
      </Table.Body>
    </Table.Root>

    {#if showPagination && total > 0}
      <div class="flex flex-wrap items-center justify-between gap-2 border-t px-4 py-2 text-sm">
        <span class="text-muted-foreground text-xs whitespace-nowrap">
          Page {page} of {pageCount} · {total} total
        </span>
        <div class="flex items-center gap-1">
          <Button
            variant="ghost"
            size="icon-sm"
            onclick={() => setServerPage(1)}
            disabled={page <= 1}
            title="First page"
          >
            <ChevronsLeft />
          </Button>
          <Button
            variant="ghost"
            size="icon-sm"
            onclick={() => setServerPage(page - 1)}
            disabled={page <= 1}
            title="Previous page"
          >
            <ChevronLeft />
          </Button>
          {#each visiblePages as pageNumber (pageNumber)}
            <Button
              variant={pageNumber === page ? "secondary" : "ghost"}
              size="sm"
              class="h-7 min-w-7 px-2 text-xs"
              onclick={() => setServerPage(pageNumber)}
              disabled={pageNumber === page}
            >
              {pageNumber}
            </Button>
          {/each}
          <Button
            variant="ghost"
            size="icon-sm"
            onclick={() => setServerPage(page + 1)}
            disabled={page >= pageCount}
            title="Next page"
          >
            <ChevronRight />
          </Button>
          <Button
            variant="ghost"
            size="icon-sm"
            onclick={() => setServerPage(pageCount)}
            disabled={page >= pageCount}
            title="Last page"
          >
            <ChevronsRight />
          </Button>
        </div>
      </div>
    {/if}
  </Card.Content>
</Card.Root>

<CaptureDialog
  capture={selectedCapture}
  activity={selectedActivity}
  open={dialogOpen}
  onclose={closeDialog}
  ondelete={deleteSelectedCapture}
/>

<ExportDialog
  markdown={exportMarkdown}
  captureScreenshot={captureScreenshot}
  fileName={exportFileName}
  open={exportOpen}
  onclose={closeExport}
/>
