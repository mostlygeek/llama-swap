<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { localSize, type Local } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let { file }: { file: Local } = $props();
  const selectorSets = $derived(m.status?.selectors?.filter((set) => set.targets.some((id) => file.registered?.includes(id))) ?? []);
</script>

<Dialog.Header>
  <Dialog.Title>{file.paths && file.paths.length > 1 ? "Delete this asset set?" : "Delete this model file?"}</Dialog.Title>
  <Dialog.Description class="wrap-anywhere">{file.path}</Dialog.Description>
</Dialog.Header>
<p>{localSize(file)} · {file.paths && file.paths.length > 1 ? "All listed files" : "The file and all parts"} will be deleted from disk.</p>
{#if file.registered?.length}
  <p>
    Also removes <strong>{file.registered.join(", ")}</strong> from the config (backup kept). This runs as a task once no
    model is loaded.
  </p>
  {#each selectorSets as set (set.id)}<p>Only registrations that use this file are removed. Selector <strong>{set.id}</strong> keeps its other targets.</p>{/each}
{/if}
<strong class="text-destructive">This cannot be undone.</strong>
<Dialog.Footer>
  <Button variant="outline" disabled={m.loading} onclick={() => m.close()}>Cancel</Button>
  <Button
    variant="destructive"
    disabled={m.loading || (!file.registered?.length && !!m.running.length)}
    onclick={() => m.remove()}
  >
    Delete permanently
  </Button>
</Dialog.Footer>
