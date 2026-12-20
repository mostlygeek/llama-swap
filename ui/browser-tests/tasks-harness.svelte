<script lang="ts">
  import TasksPanel from "../src/components/manager/TasksPanel.svelte";
  import { provideManager, type ManagerStore } from "../src/lib/managerStore.svelte";

  const task = $state({ id: "download-1", kind: "download", title: "org/model", state: "running", bytesDone: 10, bytesTotal: 100, message: "model.gguf" });
  const interruptedMove = $state({ id: "move-1", kind: "move", title: "model.gguf", state: "interrupted", moveFinishAvailable: true, bytesDone: 100, bytesTotal: 100, message: "destination is registered" });
  const actions = $state<string[]>([]);
  const manager = {
    loading: false,
    tasks: [task, interruptedMove],
    orphans: [],
    revisionPrompt: undefined,
    pause(id: string) { actions.push(`pause:${id}`); task.state = "paused"; },
    resume(id: string) { actions.push(`resume:${id}`); task.state = "running"; },
    async cancel(id: string, discard = false) { actions.push(`cancel:${id}:${discard}`); },
    finishMove(id: string) { actions.push(`finish-move:${id}`); },
    async deleteOrphan() {},
  };
  provideManager(manager as unknown as ManagerStore);
</script>

<TasksPanel />
<output data-testid="task-actions">{JSON.stringify(actions)}</output>
