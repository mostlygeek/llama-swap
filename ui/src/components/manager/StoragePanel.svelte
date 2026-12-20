<script lang="ts">
  import { HardDrive, LoaderCircle, Search, Trash2 } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import * as Dialog from "$lib/components/ui/dialog";
  import { bytes, type StorageItem } from "$lib/manager";
  import type { SettingsStore } from "$lib/managerSettingsStore.svelte";

  let { m }: { m: SettingsStore } = $props();
  let selected = $state<string[]>([]);
  let confirmOpen = $state(false);

  type Row = { key: string; items: StorageItem[] };
  function rows(items: StorageItem[]): Row[] {
    const grouped = new Map<string, StorageItem[]>();
    for (const item of items) {
      const key = item.group || item.identity;
      grouped.set(key, [...(grouped.get(key) ?? []), item]);
    }
    return [...grouped].map(([key, files]) => ({ key, items: files.sort((a, b) => a.path.localeCompare(b.path)) }));
  }
  let leftoverRows = $derived(rows(m.storageItems.filter((item) => item.kind !== "unused_model")));
  let unusedRows = $derived(rows(m.storageItems.filter((item) => item.kind === "unused_model")));
  let leftoverKinds = $derived([...new Set(leftoverRows.map((row) => row.items[0].kind))].sort());
  let selectedItems = $derived(m.storageItems.filter((item) => selected.includes(item.identity)));
  let selectedBytes = $derived(selectedItems.reduce((sum, item) => sum + item.size, 0));
  let selectedRows = $derived([...leftoverRows, ...unusedRows].filter((row) => row.items.some((item) => selected.includes(item.identity))).length);
  let selectedUnusedRows = $derived(unusedRows.filter((row) => row.items.some((item) => selected.includes(item.identity))));

  const kindLabels: Record<string, string> = {
    duplicate: "Duplicate model file",
    partial_download: "Partial download",
    incomplete_model: "Incomplete model",
    config_backup: "Old configuration backup",
    manager_temp: "Old manager temporary",
    unused_model: "Unused model",
  };
  const skipReasons: Record<string, string> = {
    active_task: "A task still uses this file.",
    changed: "The file changed after the list was loaded.",
    file_open: "A process still has this file open.",
    in_use: "A current model configuration uses this file.",
    outside_storage_root: "The file is outside an allowed storage folder.",
    remove_failed: "The file could not be removed.",
    storage_root_changed: "The storage folder changed.",
    storage_root_unavailable: "The storage folder could not be opened.",
    usage_unverified: "Model usage could not be checked safely.",
    duplicate_primary_preserved: "Kept as the remaining copy of a selected duplicate pair.",
    cancelled: "The task was cancelled before this file was removed.",
  };

  function rowName(row: Row) {
    if (row.items.length > 1 && row.items[0].group) {
      const path = row.items[0].path;
      return path.slice(path.lastIndexOf("/") + 1).replace(/-\d{5}-of-\d{5}(?=\.gguf$)/i, "");
    }
    return row.items[0]?.path.split(/[\\/]/).pop() ?? "Storage item";
  }

  function rowChecked(row: Row) {
    return row.items.length > 0 && row.items.every((item) => selected.includes(item.identity));
  }

  function toggleRow(row: Row, checked: boolean) {
    const ids = new Set(selected);
    for (const item of row.items) checked ? ids.add(item.identity) : ids.delete(item.identity);
    selected = [...ids];
  }

  function selectAllLeftovers() {
    selected = [...new Set([...selected, ...leftoverRows.flatMap((row) => row.items.map((item) => item.identity))])];
  }

  async function removeSelected() {
    const identities = [...selected];
    if (await m.deleteStorage(identities)) {
      selected = [];
      confirmOpen = false;
    }
  }

  $effect(() => {
    if (m.response && !m.storageLoaded) void m.loadStorage();
  });
</script>

<section class="min-w-0 space-y-4 rounded-lg border p-4 text-sm" aria-labelledby="storage-title">
  <header class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h4 id="storage-title" class="font-semibold">Storage</h4>
      <p class="text-xs text-muted-foreground">Disk usage and files that may be safe to remove.</p>
    </div>
    {#if m.response}
      <div class="flex flex-wrap gap-2">
        <Button size="sm" variant="outline" disabled={m.storageLoading} onclick={() => m.loadStorage()}>
          {#if m.storageLoading}<LoaderCircle class="size-4 animate-spin" />{:else}<Search class="size-4" />{/if}
          Find leftovers
        </Button>
        <Button size="sm" variant="outline" disabled={m.storageLoading} onclick={() => m.findStorageDuplicates()}>
          Find duplicates
        </Button>
      </div>
    {/if}
  </header>

  {#if !m.response}
    <p class="text-muted-foreground">Sign in to Model Manager to inspect storage.</p>
  {:else}
    <p class="text-xs text-muted-foreground">Find duplicates reads model files to compare their contents.</p>
    {#if m.storageError}<p role="alert" class="text-destructive">{m.storageError}</p>{/if}

    <div class="grid gap-3 [grid-template-columns:repeat(auto-fit,minmax(min(100%,18rem),1fr))]">
      {#each m.storageDevices as device (device.identity)}
        {@const total = Math.max(1, device.totalBytes)}
        <article class="min-w-0 space-y-2 rounded-md border p-3">
          <div class="flex items-center gap-2 font-medium" title={device.identity}><HardDrive class="size-4 shrink-0" />{device.paths[0] ?? "Local storage"}</div>
          {#if device.error}
            <p class="text-destructive">{device.error}</p>
          {:else}
            <div class="flex h-3 overflow-hidden rounded-full bg-muted" role="img" aria-label={`Disk usage for ${device.paths[0] ?? device.identity}`}>
              <span class="bg-primary" style={`width:${device.inUseBytes / total * 100}%`}></span>
              <span class="bg-sky-500" style={`width:${device.unconfiguredBytes / total * 100}%`}></span>
              <span class="bg-amber-500" style={`width:${device.leftoverBytes / total * 100}%`}></span>
              <span class="bg-slate-400" style={`width:${device.otherBytes / total * 100}%`}></span>
              <span class="bg-emerald-500" style={`width:${device.freeBytes / total * 100}%`}></span>
            </div>
            <div class="grid grid-cols-2 gap-x-3 gap-y-1 text-xs">
              <span>In use: {bytes(device.inUseBytes)}</span><span>Free: {bytes(device.freeBytes)}</span>
              <span>Unused models: {bytes(device.unconfiguredBytes)}</span><span>Leftovers: {bytes(device.leftoverBytes)}</span>
              <span>Other: {bytes(device.otherBytes)}</span><span>Total: {bytes(device.totalBytes)}</span>
            </div>
            {#each device.paths.slice(1) as path}<p class="break-all text-xs text-muted-foreground">{path}</p>{/each}
          {/if}
        </article>
      {:else}
        <p class="text-muted-foreground">No local storage disks were detected.</p>
      {/each}
    </div>

    {#if m.storageTask}
      <div class="space-y-2 rounded-md border p-3" aria-live="polite">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <strong>{m.storageTaskAction === "scan" ? "Duplicate scan" : "Storage deletion"}: {m.storageTask.state}</strong>
          {#if m.storageTask.state === "queued" || m.storageTask.state === "running"}
            <Button size="sm" variant="outline" disabled={m.storageLoading} onclick={() => m.cancelStorageTask()}>Cancel task</Button>
          {/if}
        </div>
        {#if m.storageTask.bytesTotal > 0}
          <progress class="w-full accent-primary" aria-label="Storage task progress" value={m.storageTask.bytesDone} max={m.storageTask.bytesTotal}></progress>
        {/if}
        {#if m.storageTask.error}<p role="alert" class="text-destructive">{m.storageTask.error}</p>{/if}
        {#if m.storageTaskAction === "scan" && m.storageTask.state === "done" && m.storageTask.result?.duplicates?.length === 0}
          <p>No exact duplicates found.</p>
        {/if}
        {#if m.storageTaskAction === "delete" && m.storageTask.result?.entries}
          {@const removed = m.storageTask.result.entries.filter((entry) => entry.status === "deleted").length}
          <p>{removed} file{removed === 1 ? "" : "s"} removed.</p>
          {#each m.storageTask.result.entries.filter((entry) => entry.status === "skipped") as entry (entry.identity)}
            <p class="break-all text-amber-700 dark:text-amber-400"><code>{entry.path}</code> — {skipReasons[entry.code ?? ""] ?? "The file was kept because it could not be verified."}</p>
          {/each}
        {/if}
      </div>
    {/if}

    {#if m.storageItems.length}
      <div class="flex flex-wrap items-center gap-2 border-b pb-3">
        <Button size="sm" variant="outline" disabled={!leftoverRows.length || m.storageLoading} onclick={selectAllLeftovers}>Select all leftovers</Button>
        <Button size="sm" variant="ghost" disabled={!selected.length || m.storageLoading} onclick={() => (selected = [])}>Clear selection</Button>
        <span class="ml-auto text-xs text-muted-foreground">{selectedRows} selected · {selectedItems.length} files · {bytes(selectedBytes)}</span>
        <Button size="sm" variant="destructive" disabled={!selected.length || m.storageLoading} onclick={() => (confirmOpen = true)}><Trash2 class="size-4" />Delete selected</Button>
      </div>

      {#if leftoverRows.length}
        <section class="space-y-2" aria-labelledby="leftovers-heading">
          <h5 id="leftovers-heading" class="font-medium">Leftovers</h5>
          {#each leftoverKinds as kind (kind)}
            <section class="space-y-2" aria-label={kindLabels[kind] ?? kind}>
              <h6 class="pt-2 text-xs font-semibold uppercase tracking-wide text-muted-foreground">{kindLabels[kind] ?? kind}</h6>
              {#each leftoverRows.filter((row) => row.items[0].kind === kind) as row (row.key)}
                <article class="min-w-0 space-y-2 rounded-md border p-3">
                  <div class="flex min-w-0 items-start gap-3">
                    <input type="checkbox" aria-label={`Select ${rowName(row)}`} checked={rowChecked(row)} onchange={(event) => toggleRow(row, event.currentTarget.checked)} />
                    <div class="min-w-0 flex-1">
                      <p class="font-medium">{rowName(row)}</p>
                      {#if row.items.length > 1}<p class="text-xs text-muted-foreground">{row.items.length} files · {bytes(row.items.reduce((sum, item) => sum + item.size, 0))}</p>{/if}
                      {#each row.items as item (item.identity)}
                        <p class="mt-1 break-all text-xs"><code>{item.path}</code><span class="ml-2 text-muted-foreground">{bytes(item.size)}</span></p>
                        {#if item.duplicateOf}<p class="break-all text-xs text-muted-foreground">Duplicate of <code>{item.duplicateOf}</code></p>{/if}
                        {#if item.role === "vision_file"}<p class="text-xs text-muted-foreground">Vision file</p>{/if}
                        {#if item.role === "draft_model"}<p class="text-xs text-muted-foreground">Draft model</p>{/if}
                        {#if item.folderModelInUse}<p class="text-xs text-muted-foreground">Another model in this folder is in use.</p>{/if}
                      {/each}
                    </div>
                  </div>
                </article>
              {/each}
            </section>
          {/each}
        </section>
      {/if}

      <section class="space-y-2" aria-labelledby="unused-heading">
        <h5 id="unused-heading" class="font-medium">Unused models</h5>
        {#if unusedRows.length}
          <p class="text-xs text-muted-foreground">These models are not selected by default. Select them individually or by model group.</p>
          {#each unusedRows as row (row.key)}
            {@const first = row.items[0]}
            <article class="min-w-0 rounded-md border p-3">
              <div class="flex min-w-0 items-start gap-3">
                <input type="checkbox" aria-label={`Select unused model ${rowName(row)}`} checked={rowChecked(row)} onchange={(event) => toggleRow(row, event.currentTarget.checked)} />
                <div class="min-w-0 flex-1">
                  <p class="font-medium">{first.role === "vision_file" ? "Vision file" : first.role === "draft_model" ? "Draft model" : "Unused model"} · {rowName(row)}</p>
                  {#each row.items as item (item.identity)}
                    <p class="mt-1 break-all text-xs"><code>{item.path}</code><span class="ml-2 text-muted-foreground">{bytes(item.size)}</span></p>
                    {#if item.folderModelInUse}<p class="text-xs text-muted-foreground">Another model in this folder is in use.</p>{/if}
                    {#if item.duplicateOf}<p class="break-all text-xs text-muted-foreground">Duplicate of <code>{item.duplicateOf}</code></p>{/if}
                  {/each}
                </div>
              </div>
            </article>
          {/each}
        {:else}<p class="text-muted-foreground">No unused models found.</p>{/if}
      </section>
    {:else if m.storageLoaded}
      <p class="text-muted-foreground">No storage leftovers found.</p>
    {/if}
  {/if}
</section>

<Dialog.Root bind:open={confirmOpen}>
  <Dialog.Content>
    <Dialog.Header>
      <Dialog.Title>Delete selected files?</Dialog.Title>
      <Dialog.Description>
        This cannot be undone. This selection includes {selectedRows} item{selectedRows === 1 ? "" : "s"}, {selectedItems.length} file{selectedItems.length === 1 ? "" : "s"}, totaling {bytes(selectedBytes)}.
        {#if selectedUnusedRows.length}
          It includes {selectedUnusedRows.length} unused model{selectedUnusedRows.length === 1 ? "" : "s"}: {selectedUnusedRows.map(rowName).join(", ")}.
        {:else}It includes no unused models.{/if}
      </Dialog.Description>
    </Dialog.Header>
    <Dialog.Footer>
      <Button variant="outline" disabled={m.storageLoading} onclick={() => (confirmOpen = false)}>Cancel</Button>
      <Button variant="destructive" disabled={m.storageLoading || !selected.length} onclick={removeSelected}>Delete files</Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>
