<script lang="ts">
  import { untrack } from "svelte";
  import { ChartNoAxesCombined, Rows3, Table2 } from "@lucide/svelte";
  import type { ActivityDiagnostics, ActivityOverview, ActivityWindow, RecordedActivityModel } from "../lib/types";
  import { activityRevision, getActivityDiagnostics, getActivityOverview, inflightRequestEntries } from "../stores/api";
  import { connectionState } from "../stores/theme";
  import { persistentStore } from "../stores/persistent";
  import {
    normalizeActivityModalities,
    normalizeActivityTab,
    type ActivityTab,
  } from "../lib/activityView";
  import {
    emptyActivityFilters,
    normalizeActivityFilters,
    type ActivityFilters,
  } from "../lib/activityFilters";
  import ActivityGraphs from "./ActivityGraphs.svelte";
  import ActivityDiagnosticGraphs from "./ActivityDiagnosticGraphs.svelte";
  import ActivityTablePanel from "./ActivityTablePanel.svelte";
  import ActivityTaskGraphs from "./ActivityTaskGraphs.svelte";
  import SegmentedControl from "./SegmentedControl.svelte";
  import ActivityModelFilter from "./ActivityModelFilter.svelte";
  import { activeModality, modalityLabel, modalities, modalityTasks, recordedModalities, type Modality } from "../lib/modality";
  import { Button } from "$lib/components/ui/button/index.js";
  import * as Tabs from "$lib/components/ui/tabs/index.js";

  let { modelId }: { modelId?: string } = $props();
  const storagePrefix = untrack(() => modelId ? "model-detail" : "activity");
  const preferencePrefix = storagePrefix === "activity" ? "activity" : "model-detail-activity";

  const windows = [
    { label: "1h", value: "1h" },
    { label: "12h", value: "12h" },
    { label: "24h", value: "24h" },
    { label: "7d", value: "7d" },
    { label: "30d", value: "30d" },
  ] as const;
  const storedWindow = persistentStore<ActivityWindow>(`${preferencePrefix}-graph-window`, "7d");
  const selectedWindow = $derived(windows.find((window) => window.value === $storedWindow)?.value ?? "7d");
  const windowIndex = $derived(windows.findIndex((window) => window.value === selectedWindow));
  const selectedModels = persistentStore<string[]>("activity-models", []);
  const storedTab = persistentStore<string>(`${preferencePrefix}-tab`, "graphs");
  const tab = $derived(normalizeActivityTab($storedTab));
  // The shared modality choice saved by older builds seeds each tab once;
  // the per-tab store takes over as soon as it exists.
  const legacyModality = untrack(() => {
    if (typeof window === "undefined") return null;
    try {
      const saved = localStorage.getItem(`${preferencePrefix}-modality`);
      const parsed = saved === null ? null : JSON.parse(saved);
      return typeof parsed === "string" && (parsed === "all" || modalities.some(({ key }) => key === parsed)) ? parsed : null;
    } catch {
      return null;
    }
  });
  const storedModalities = persistentStore<Partial<Record<ActivityTab, string>>>(
    `${preferencePrefix}-modalities`,
    legacyModality ? { graphs: legacyModality, diagnostics: legacyModality, table: legacyModality } : {},
  );
  const storedModalityChoice = $derived(normalizeActivityModalities($storedModalities)[tab]);
  const storedGrouped = persistentStore<boolean>(`${preferencePrefix}-grouped`, false);
  const storedFilters = persistentStore<ActivityFilters>(`${preferencePrefix}-filters`, emptyActivityFilters());

  const modelScope = $derived(modelId ? [modelId] : $selectedModels);

  // Data is kept with the modality it was loaded for, which decides its graphs.
  let overview = $state.raw<{ data: ActivityOverview; modality: Modality | null } | null>(null);
  let diagnostics = $state.raw<{ data: ActivityDiagnostics; modality: Modality | null } | null>(null);
  let recordedTasks = $state.raw<string[] | null>(null);
  let recordedModels = $state<RecordedActivityModel[]>([]);
  let graphError = $state(false);
  let graphPending = $state(false);
  // svelte-ignore state_referenced_locally
  let filters = $state<ActivityFilters>(normalizeActivityFilters($storedFilters));

  const available = $derived(recordedModalities(recordedTasks ?? []));
  const modality = $derived(activeModality(storedModalityChoice, recordedTasks));
  const choices = $derived<(Modality | null)[]>([null, ...available]);
  const grouped = $derived($storedGrouped && modality === null && available.length > 1);

  let requestID = 0;
  let refreshTimer: ReturnType<typeof setTimeout> | null = null;
  let lastRefresh = 0;

  function cancelScheduledRefresh() {
    if (refreshTimer !== null) clearTimeout(refreshTimer);
    refreshTimer = null;
  }

  async function refreshActivity() {
    cancelScheduledRefresh();
    lastRefresh = Date.now();
    const id = ++requestID;

    const shown = modality;
    const shownTab = tab;
    const tasks = modalityTasks(shown, recordedTasks ?? []);
    graphPending = true;
    try {
      // The table needs the overview too, to know which modalities there are.
      const data = tab === "diagnostics"
        ? await getActivityDiagnostics(selectedWindow, modelScope, tasks)
        : await getActivityOverview(selectedWindow, modelScope, tasks);
      if (id !== requestID) return;
      if ("prompt_sizes" in data) diagnostics = { data, modality: shown };
      // The table fetch only supplies recorded_models/tasks; caching its
      // overview would show the table's modality under the graphs' choice.
      else if (shownTab === "graphs") overview = { data, modality: shown };
      recordedModels = data.recorded_models;
      recordedTasks = data.recorded_tasks;
      graphError = false;
    } catch (error) {
      if (id !== requestID) return;
      graphError = true;
      console.error("Failed to refresh activity graphs:", error);
    } finally {
      if (id === requestID) graphPending = false;
    }
  }

  function scheduleRefresh() {
    if (refreshTimer !== null) return;
    const wait = Math.max(0, 1000 - (Date.now() - lastRefresh));
    refreshTimer = setTimeout(refreshActivity, wait);
  }

  $effect(() => {
    if ($connectionState !== "connected") return;
    modelScope;
    modality;
    tab;
    selectedWindow;
    graphError = false;
    untrack(refreshActivity);
    const timer = setInterval(scheduleRefresh, 60_000);
    return () => {
      requestID++;
      graphPending = false;
      cancelScheduledRefresh();
      clearInterval(timer);
    };
  });

  let seenRevision = $activityRevision;
  $effect(() => {
    if ($connectionState !== "connected") return;
    const revision = $activityRevision;
    untrack(() => {
      if (revision === seenRevision) return;
      seenRevision = revision;
      if (tab !== "diagnostics") scheduleRefresh();
    });
  });
</script>

{#snippet table(key: Modality | null, section: boolean, showInflight: boolean)}
  <ActivityTablePanel
    modality={key}
    tasks={modalityTasks(key, recordedTasks ?? [])}
    {modelScope}
    {storagePrefix}
    pageSizeKey={`${preferencePrefix}${section ? "-grouped" : ""}-page-size`}
    defaultPageSize={section ? 5 : 25}
    inflightRequests={$inflightRequestEntries.filter((request) => !modelScope.length || modelScope.includes(request.model))}
    {showInflight}
    showModelColumn={!modelId}
    {filters}
    onFiltersChange={(next) => {
      filters = next;
      storedFilters.set(next);
    }}
    compact={!!modelId || section}
    title={section && key ? modalityLabel(key) : modelId ? "Recent Activity" : undefined}
    cardClass={modelId || section ? undefined : "min-h-[30rem] overflow-auto"}
    emptyMessage={modelId ? "No activity recorded for this model" : "No activity recorded"}
  />
{/snippet}

<Tabs.Root value={tab} onValueChange={(value) => value && storedTab.set(value)} class="gap-4 pb-6">
  <div class="border-border flex flex-wrap items-center justify-between gap-x-4 gap-y-3 border-b pb-3">
    <Tabs.List aria-label="Activity views">
      <Tabs.Trigger value="graphs"><ChartNoAxesCombined class="size-4" /> Graphs</Tabs.Trigger>
      <Tabs.Trigger value="diagnostics">Diagnostics</Tabs.Trigger>
      <Tabs.Trigger value="table"><Table2 class="size-4" /> Table</Tabs.Trigger>
    </Tabs.List>

    <div class="flex flex-wrap items-center gap-2">
      {#if tab !== "table"}
        <SegmentedControl items={windows} selected={windowIndex} onSelect={(index) => storedWindow.set(windows[index].value)} />
      {/if}

      {#if !modelId}
        <ActivityModelFilter
          {recordedModels}
          selected={$selectedModels}
          onChange={(next) => selectedModels.set(next)}
        />
      {/if}
    </div>
  </div>

  {#if available.length > 1}
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div role="group" aria-label="Modality" class="max-w-full overflow-x-auto p-0.5">
        <SegmentedControl
          items={choices.map((key) => ({ label: key ? modalityLabel(key) : "All" }))}
          selected={choices.indexOf(modality)}
          onSelect={(index) => storedModalities.update((current) => ({ ...current, [tab]: choices[index] ?? "all" }))}
        />
      </div>
      {#if tab === "table" && modality === null}
        <Button variant={$storedGrouped ? "default" : "outline"} size="sm" aria-pressed={$storedGrouped}
          onclick={() => storedGrouped.set(!$storedGrouped)}>
          <Rows3 class="size-4" /> Group by modality
        </Button>
      {/if}
    </div>
  {/if}

  <Tabs.Content value="graphs" aria-busy={graphPending}>
    {#if overview}
      {#if graphError || $connectionState !== "connected"}
        <p class="text-muted-foreground mb-3 text-sm" role="status">Showing the last available activity data.</p>
      {/if}
      {#if overview.modality === null || overview.modality === "text"}
        <ActivityGraphs overview={overview.data} showModelBreakdown={!modelId} showModalities={overview.modality === null} />
      {:else}
        <ActivityTaskGraphs overview={overview.data} modality={overview.modality} showModelBreakdown={!modelId} />
      {/if}
    {:else}
      <p class="border-border text-muted-foreground rounded-xl border p-6 text-sm" role="status">
        {graphError || $connectionState === "disconnected" ? "Activity graphs are unavailable." : "Loading activity graphs…"}
      </p>
    {/if}
  </Tabs.Content>

  <Tabs.Content value="diagnostics" aria-busy={graphPending}>
    {#if diagnostics}
      {#if graphError || $connectionState !== "connected"}
        <p class="text-muted-foreground mb-3 text-sm" role="status">Showing the last available activity data.</p>
      {/if}
      <ActivityDiagnosticGraphs
        data={diagnostics.data}
        compareModels={!modelId}
        showTokens={diagnostics.modality === null || diagnostics.modality === "text"}
      />
    {:else}
      <p class="border-border text-muted-foreground rounded-xl border p-6 text-sm" role="status">
        {graphError || $connectionState === "disconnected" ? "Activity diagnostics are unavailable." : "Loading activity diagnostics…"}
      </p>
    {/if}
  </Tabs.Content>

  <Tabs.Content value="table">
    {#if grouped}
      {#each available as key, i (key)}
        {@render table(key, true, i === 0)}
      {/each}
    {:else}
      {#key modality}
        {@render table(modality, false, true)}
      {/key}
    {/if}
  </Tabs.Content>
</Tabs.Root>
