<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { localSize, type Local } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let { file }: { file: Local } = $props();
</script>

<Dialog.Header>
  <Dialog.Title>Delete this GGUF?</Dialog.Title>
  <Dialog.Description class="wrap-anywhere">{file.path}</Dialog.Description>
</Dialog.Header>
<p>{localSize(file)} · All parts will be deleted from disk.</p>
{#if file.registered?.length}
  <p>
    Also removes <strong>{file.registered.join(", ")}</strong> from the config (backup kept). This runs as a task once no
    model is loaded.
  </p>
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
