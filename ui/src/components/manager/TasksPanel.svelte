<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { active, bytes, progressLabel, taskStates } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  const kinds = { edit: "Edit", move: "Move", download: "Download", delete: "Delete", "storage-scan": "Storage scan", settings: "Settings", routing: "Routing", "queue-error": "Task queue" };
  let cancelTaskId = $state("");
  let deleteOrphanPath = $state("");
</script>

<div class="divide-y rounded-lg border">
  {#each m.tasks as task (task.id)}
    <div class="space-y-2 p-4 wrap-anywhere">
      <div class="flex flex-wrap items-center gap-3">
        <strong class="min-w-32 flex-1">{kinds[task.kind]} · {task.title}</strong>
        {taskStates[task.state]}
        {#if active(task) && !task.committing}
          {#if task.kind === "download"}
            <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.pause(task.id)}>Pause</Button>
          {/if}
          <Button size="sm" variant="outline" disabled={m.loading} onclick={() => (cancelTaskId = task.id)}>Cancel</Button>
        {/if}
        {#if task.kind === "download" && (task.state === "paused" || task.state === "cancelled" || task.state === "failed" || task.state === "interrupted")}
          <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.resume(task.id)}>Resume</Button>
        {/if}
        {#if task.kind === "move" && task.state === "interrupted"}
          <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.retryMove(task.id)}>Retry move</Button>
        {/if}
        {#if task.kind === "move" && task.moveFinishAvailable}
          <Button size="sm" variant="outline" disabled={m.loading || active(task)} onclick={() => m.finishMove(task.id)}>Finish move</Button>
        {/if}
      </div>
      {#if task.bytesTotal > 0}
        <progress class="w-full accent-primary" aria-label={task.title} value={task.bytesDone} max={task.bytesTotal}
        ></progress>
        <p class="text-xs text-muted-foreground">{progressLabel(task)}</p>
      {/if}
      {#if task.message}<p>{task.message}</p>{/if}
      {#if task.warning}<p class="text-amber-700 dark:text-amber-400">{task.warning}</p>{/if}
      {#if task.error}<p class="text-destructive">{task.error}</p>{/if}
      {#if task.kind === "move" && task.state === "done" && task.result?.path}
        <p>New path: <code>{task.result.path}</code></p>
      {/if}
      {#if task.result?.backup}<p>Configuration backup: <code>{task.result.backup}</code></p>{/if}
    </div>
  {:else}<p class="p-4 text-muted-foreground">No tasks in this server session.</p>{/each}
</div>

{#if m.orphans.length}
  <section class="mt-4 space-y-2 rounded-lg border p-4">
    <h3 class="font-semibold">Partial files without an active task</h3>
    {#each m.orphans as part (part.path)}
      <div class="flex flex-wrap items-center gap-3 text-sm">
        <code class="min-w-0 flex-1 break-all">{part.path}</code>
        <span>{bytes(part.size)}</span>
        {#if part.resumable && part.taskId}<Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.resume(part.taskId!)}>Resume</Button>{/if}
        <Button size="sm" variant="outline" disabled={m.loading} onclick={() => (deleteOrphanPath = part.path)}>Delete</Button>
      </div>
    {/each}
  </section>
{/if}

<Dialog.Root bind:open={() => !!cancelTaskId, (open) => { if (!open) cancelTaskId = ""; }}>
  <Dialog.Content>
    <Dialog.Header>
      <Dialog.Title>Cancel download?</Dialog.Title>
      <Dialog.Description>Choose whether to keep or delete the downloaded partial file.</Dialog.Description>
    </Dialog.Header>
    <Dialog.Footer>
      <Button variant="outline" disabled={m.loading} onclick={() => (cancelTaskId = "")}>Keep downloading</Button>
      <Button variant="outline" disabled={m.loading} onclick={async () => { const id = cancelTaskId; cancelTaskId = ""; await m.cancel(id, false); }}>Cancel, keep partial</Button>
      <Button variant="destructive" disabled={m.loading} onclick={async () => { const id = cancelTaskId; cancelTaskId = ""; await m.cancel(id, true); }}>Cancel and delete partial</Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>

<Dialog.Root bind:open={() => !!deleteOrphanPath, (open) => { if (!open) deleteOrphanPath = ""; }}>
  <Dialog.Content>
    <Dialog.Header><Dialog.Title>Delete partial file?</Dialog.Title><Dialog.Description class="break-all">{deleteOrphanPath}</Dialog.Description></Dialog.Header>
    <Dialog.Footer>
      <Button variant="outline" disabled={m.loading} onclick={() => (deleteOrphanPath = "")}>Keep file</Button>
      <Button variant="destructive" disabled={m.loading} onclick={async () => { const path = deleteOrphanPath; deleteOrphanPath = ""; await m.deleteOrphan(path); }}>Delete partial</Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>

<Dialog.Root bind:open={() => !!m.revisionPrompt, (open) => { if (!open) m.revisionPrompt = undefined; }}>
  <Dialog.Content>
    <Dialog.Header>
      <Dialog.Title>Repository revision changed</Dialog.Title>
      <Dialog.Description>The saved download is pinned to its original revision. The repository now reports {m.revisionPrompt?.sha}. Choose which version to resume.</Dialog.Description>
    </Dialog.Header>
    <Dialog.Footer>
      <Button variant="outline" disabled={m.loading} onclick={() => (m.revisionPrompt = undefined)}>Not now</Button>
      <Button variant="outline" disabled={m.loading} onclick={() => m.resume(m.revisionPrompt!.id, "pinned")}>Resume pinned version</Button>
      <Button disabled={m.loading} onclick={() => m.resume(m.revisionPrompt!.id, "latest")}>Use latest version</Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>
