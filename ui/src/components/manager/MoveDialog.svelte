<script lang="ts">
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { bytes, hasRoom, diskName, localSize, type Local } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  const m = useManager();
  let { file }: { file: Local } = $props();
  const selectorSets = $derived(m.status?.selectors?.filter((set) => set.targets.some((id) => file.registered?.includes(id))) ?? []);
  let target = $derived(m.disks.find((d) => d.id === m.target && d.id !== file.dir));
  let fits = $derived(hasRoom(target, file.size, m.margin));
</script>

<Dialog.Header>
  <Dialog.Title>Move to {target ? diskName(target) : "another disk"}?</Dialog.Title>
  <Dialog.Description class="wrap-anywhere">{file.path}</Dialog.Description>
</Dialog.Header>
{#if target}
  <dl class="grid min-w-0 grid-cols-[auto_1fr] gap-x-4 gap-y-2 tabular-nums">
    <dt>Destination</dt>
    <dd class="wrap-anywhere">{target.path}</dd>
    <dt>Size</dt>
    <dd>{localSize(file)}</dd>
    <dt>Free after move</dt>
    <dd>
      {bytes(Math.max(0, target.freeBytes - file.size))} · {m.margin}% reserved
    </dd>
  </dl>
  {#if file.parts > 1}<p>{file.paths && file.paths.length > 1 ? "All listed assets" : "All parts"} will move. The server checks their combined size before queuing the move.</p>{/if}
{/if}
{#if !fits}<p role="alert" class="text-destructive">
    The destination is unavailable or has insufficient space after the required reserve.
  </p>{/if}
{#if file.registered?.length}
  <p class="wrap-anywhere">
    {file.registered.join(", ")} will point to the new path. The config is updated when the server is idle, then llama-swap
    reloads.
  </p>
  {#each selectorSets as set (set.id)}<p>Registrations that use this file will point to the moved GGUF. Other registrations and selector targets remain unchanged.</p>{/each}
{/if}
<Dialog.Footer>
  <Button variant="outline" disabled={m.loading} onclick={() => m.close()}>Cancel</Button>
  <Button disabled={!fits || m.loading} onclick={() => m.move()}>Move</Button>
</Dialog.Footer>
