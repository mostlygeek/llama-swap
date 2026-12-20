<script lang="ts">
  import { Plus, HardDrive, Trash2 } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { dirFromMount, type Directory, type Mount } from "$lib/managerSettings";
  import StorageMeter from "../StorageMeter.svelte";
  let { dirs = $bindable(), mounts }: { dirs: Directory[]; mounts: Mount[] } = $props();
  let picking = $state(false);
  // The mount holding a directory: the longest mount path that prefixes it.
  function mountOf(path: string) {
    return mounts
      .filter((m) => path === m.path || path.startsWith(m.path.replace(/\/$/, "") + "/"))
      .sort((a, b) => b.path.length - a.path.length)[0];
  }
  function add(dir: Directory) {
    dirs = [...dirs, dir];
    picking = false;
  }
</script>

<section class="space-y-3">
  <div class="flex items-center justify-between gap-2">
    <h5 class="font-medium">Disks</h5>
    <Button size="sm" variant="outline" aria-expanded={picking} onclick={() => (picking = !picking)}>
      {#if picking}Cancel{:else}<Plus />Add disk{/if}
    </Button>
  </div>
  {#if picking}
    <div class="space-y-2 rounded-lg border p-3">
      <p class="text-xs text-muted-foreground">
        Pick a disk of this machine. ID, label and directory are filled in and can be edited.
      </p>
      <div class="grid gap-2 [grid-template-columns:repeat(auto-fit,minmax(min(100%,13rem),1fr))]">
        {#each mounts as mount}
          <button
            type="button"
            class="rounded-md border p-2.5 text-left hover:bg-muted/40 disabled:opacity-50"
            disabled={mount.readOnly}
            onclick={() => add(dirFromMount(mount, dirs))}
          >
            <span class="flex items-center gap-2 font-medium wrap-anywhere">
              <HardDrive class="size-4 shrink-0" />{mount.path}{mount.kind ? " · " + mount.kind.toUpperCase() : ""}{mount.readOnly
                ? " (read-only)"
                : ""}
            </span>
            <span class="block text-xs text-muted-foreground wrap-anywhere">{mount.device} · {mount.fstype}</span>
            <StorageMeter freeBytes={mount.freeBytes} totalBytes={mount.totalBytes} />
          </button>
        {:else}<p class="text-xs">No local mounts reported.</p>{/each}
      </div>
      <Button variant="ghost" size="sm" onclick={() => add({ id: "", label: "", path: "" })}>Enter path manually</Button>
    </div>
  {/if}
  {#if dirs.length}
    <div class="overflow-x-auto">
      <table class="w-full text-left text-xs">
        <thead class="text-muted-foreground">
          <tr>
            <th class="py-1 font-normal">ID</th>
            <th class="hidden px-2 font-normal sm:table-cell">Label</th>
            <th class="px-2 font-normal">Directory</th>
            <th class="px-2 font-normal">Type</th>
            <th class="hidden px-2 font-normal sm:table-cell">Free</th>
            <th><span class="sr-only">Remove</span></th>
          </tr>
        </thead>
        <tbody class="divide-y">
          {#each dirs as dir, i (dir)}
            {@const mount = mountOf(dir.path)}
            <tr>
              <td class="w-16 py-1 align-top sm:w-24 sm:align-middle"
                ><Input class="h-7 text-xs" required maxlength={32} placeholder="hdd" aria-label="Disk ID" bind:value={dir.id} />
                <Input class="mt-1 h-7 text-xs sm:hidden" placeholder="HDD" aria-label="Disk label" bind:value={dir.label} /></td
              >
              <td class="hidden w-28 px-2 sm:table-cell"
                ><Input class="h-7 text-xs" placeholder="HDD" aria-label="Disk label" bind:value={dir.label} /></td
              >
              <td class="px-2"
                ><Input
                  class="h-7 font-mono text-xs"
                  required
                  placeholder="/models/gguf"
                  aria-label="Directory path"
                  bind:value={dir.path}
                />
                <span class="mt-1 block sm:hidden">
                  {#if mount}<StorageMeter freeBytes={mount.freeBytes} totalBytes={mount.totalBytes} />{/if}
                </span></td
              >
              <td class="hidden w-32 px-2 sm:table-cell">
                {#if mount}<StorageMeter freeBytes={mount.freeBytes} totalBytes={mount.totalBytes} />{:else}<span
                    class="text-muted-foreground">—</span
                  >{/if}
              </td>
              <td class="px-2"><select aria-label={`Directory type ${dir.id || i + 1}`} class="h-7 rounded border bg-background px-1 text-xs" bind:value={dir.kind}><option value="gguf">GGUF downloads</option><option value="assets">Model assets</option></select></td>
              <td class="w-8 text-right">
                <Button
                  size="icon-sm"
                  variant="ghost"
                  class="text-destructive"
                  aria-label={"Remove disk " + (dir.id || i + 1)}
                  title="Remove"
                  onclick={() => dirs.splice(i, 1)}><Trash2 /></Button
                >
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {:else}<p class="text-xs text-muted-foreground">Add a directory to enable downloads.</p>{/if}
</section>
