<script lang="ts">
  import { Button } from "$lib/components/ui/button";
  import { ArrowRightLeft, Trash2 } from "@lucide/svelte";
  import { localName, localSize, diskName, localBlocks } from "$lib/manager";
  import { useManager } from "$lib/managerStore.svelte";
  import DiskUsage from "./DiskUsage.svelte";
  import MoveDialog from "./MoveDialog.svelte";
  import RegisterDialog from "./RegisterDialog.svelte";
  import DeleteDialog from "./DeleteDialog.svelte";
  import Message from "./Message.svelte";
  import Why from "./Why.svelte";
  import * as DropdownMenu from "$lib/components/ui/dropdown-menu";
  import * as Dialog from "$lib/components/ui/dialog";
  const m = useManager();
</script>

<div class="space-y-4">
  <DiskUsage />
  {#each [false, true] as registered}
    <h4 class="font-semibold">{registered ? "Registered" : "Not registered"}</h4>
    <div class="divide-y rounded-lg border">
      {#each registered ? m.models.filter((f) => f.registered?.length) : m.pending as f}
        {@const targets = m.disks.filter((d) => d.id !== f.dir)}
        {@const why = localBlocks(f, m.disks, m.templates.length, m.running)}
        {@const sourceDisk = m.disks.find((d) => d.id === f.dir)}
        {@const fastDisk = m.disks.find((d) => d.id !== f.dir && /nvme|ssd/i.test(d.label + " " + d.id))}
        {@const activeReservation = fastDisk ? m.tasks.filter((t) => (t.resume?.dir === fastDisk.id || t.moveTargetDir === fastDisk.id) && ["queued", "running", "paused", "interrupted"].includes(t.state)).reduce((sum, t) => sum + (t.reservedBytes ?? 0), 0) : 0}
        {@const shortBytes = fastDisk ? Math.max(0, f.size + fastDisk.totalBytes * m.margin / 100 + activeReservation - fastDisk.freeBytes) : 0}
        {@const selectorSets = m.status?.selectors?.filter((set) => set.targets.some((id) => f.registered?.includes(id))) ?? []}
        <div class="space-y-2 p-3">
          <div class="flex flex-wrap items-center gap-3">
            <div class="min-w-44 flex-1 wrap-anywhere">
              <p class="font-medium">{localName(f)}</p>
              <p class="text-xs text-muted-foreground">
                {f.dir} · {localSize(f)}
                {f.mmproj ? "· Vision projector" : ""}
              </p>
              {#if registered && sourceDisk && /hdd/i.test(sourceDisk.label) && fastDisk}
                <p class="text-xs text-muted-foreground">Stored on HDD.</p>
                {#if shortBytes === 0}
                  <Button size="sm" variant="outline" disabled={m.loading || !!why.move || !!fastDisk.error} onclick={() => m.open("move", f, fastDisk.id)}>Move to NVMe</Button>
                {:else}
                  <p class="text-xs text-amber-700">NVMe needs {localSize({ ...f, size: shortBytes })} more free for this move.</p>
                {/if}
              {/if}
              {#each f.registered ?? [] as id}
                <a class="mr-2 text-xs underline-offset-4 hover:underline" href={"#/models/" + encodeURIComponent(id)}>
                  {id}
                </a>
                <Button variant="outline" size="sm" disabled={m.loading} onclick={() => m.edit(id)}>Edit</Button>
              {/each}
              {#each selectorSets as set (set.id)}<p class="text-xs text-muted-foreground">Target of selector {set.id}; moving or deleting this file updates only registrations that reference it. The selector keeps any other targets.</p>{/each}
            </div>
            <div class="flex flex-wrap items-center gap-2">
              {#if !registered}
                <Why why={why.register}>
                  <Button size="sm" disabled={m.loading || !!why.register} onclick={() => m.open("register", f)}>
                    Register
                  </Button>
                </Why>
              {/if}
              {#if targets.length > 1}
                <DropdownMenu.Root>
                  <DropdownMenu.Trigger
                    title={why.move || undefined}
                    disabled={m.loading || !!why.move}
                    class="inline-flex h-8 items-center gap-2 rounded-md border px-3 text-xs font-medium hover:bg-muted"
                  >
                    <ArrowRightLeft class="size-4" />Move to…
                  </DropdownMenu.Trigger>
                  <DropdownMenu.Content align="end">
                    {#each targets as d}
                      <DropdownMenu.Item disabled={!!d.error} onSelect={() => m.open("move", f, d.id)}>
                        Move to {diskName(d)}
                      </DropdownMenu.Item>
                    {/each}
                  </DropdownMenu.Content>
                </DropdownMenu.Root>
              {:else if targets.length === 1}
                {@const d = targets[0]}
                <Why why={why.move || d.error || ""}>
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={m.loading || !!why.move || !!d.error}
                    onclick={() => m.open("move", f, d.id)}
                  >
                    <ArrowRightLeft />Move to {diskName(d)}
                  </Button>
                </Why>
              {/if}
              <Why why={why.delete}>
                <Button
                  size="sm"
                  variant="outline"
                  class="text-destructive"
                  disabled={m.loading || !!why.delete}
                  onclick={() => m.open("delete", f)}
                >
                  <Trash2 />Delete
                </Button>
              </Why>
            </div>
          </div>
        </div>
      {:else}<p class="p-4 text-muted-foreground">No files in this section.</p>{/each}
    </div>
  {/each}
</div>
{#if m.selected && m.action}
  <Dialog.Root
    open={true}
    onOpenChange={(open) => {
      if (!open && !m.loading) m.close();
    }}
  >
    <Dialog.Content class="max-h-[90dvh] overflow-auto sm:max-w-2xl" showCloseButton={!m.loading}>
      {#if m.action === "register"}<RegisterDialog />
      {:else if m.action === "move"}<MoveDialog file={m.selected} />
      {:else}<DeleteDialog file={m.selected} />{/if}
      <Message />
    </Dialog.Content>
  </Dialog.Root>
{/if}
