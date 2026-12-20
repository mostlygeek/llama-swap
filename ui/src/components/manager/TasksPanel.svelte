<script lang="ts">
  import { Button } from "$lib/components/ui/button";
  import { active, progressLabel, taskStates } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  const kinds = { edit: "Edit", move: "Move", download: "Download", delete: "Delete", settings: "Settings", routing: "Routing" };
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
          <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.cancel(task.id)}>Cancel</Button>
        {/if}
        {#if task.kind === "download" && (task.state === "paused" || task.state === "cancelled" || task.state === "failed" || task.state === "interrupted")}
          <Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.resume(task.id)}>Resume</Button>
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
