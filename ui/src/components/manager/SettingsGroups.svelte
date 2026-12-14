<script lang="ts">
  import { Plus, Trash2 } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import * as Switch from "$lib/components/ui/switch";
  import { addGroup, groupMembers, removeGroup, type RoutingDraft } from "$lib/managerRouting";
  let { draft = $bindable(), active }: { draft: RoutingDraft; active: boolean } = $props();
  const members = $derived(groupMembers(draft.rows));
  let name = $state("");
  const flags = [
    { key: "swap", label: "Swap", help: "Members load one at a time" },
    { key: "exclusive", label: "Exclusive", help: "Loading a member unloads the other groups" },
    { key: "persistent", label: "Persistent", help: "Other groups never unload this one" },
  ] as const;
  function add() {
    const n = name.trim();
    if (!n || draft.groups.some((g) => g.name === n)) return;
    addGroup(draft, n);
    name = "";
  }
</script>

<div class="min-w-0 space-y-2">
  <h5 class="font-medium">Groups</h5>
  {#if !active}
    <p class="text-xs text-muted-foreground">The capacity router ignores groups; they are kept for switching back.</p>
  {/if}
  <table class="w-full table-fixed text-left text-xs">
    <thead class="text-muted-foreground">
      <tr>
        <th class="py-1 font-normal">Name</th>
        {#each flags as f (f.key)}<th class="w-14 px-1 font-normal sm:w-20" title={f.help}
            ><span class="sm:hidden">{f.label.slice(0, 4)}.</span><span class="hidden sm:inline">{f.label}</span></th
          >{/each}
        <th class="hidden w-16 px-1 font-normal sm:table-cell">Models</th>
        <th class="w-9"><span class="sr-only">Remove</span></th>
      </tr>
    </thead>
    <tbody class="divide-y">
      {#each draft.groups as g (g.name)}
        <tr>
          <td class="py-1 font-mono break-all">{g.name}</td>
          {#each flags as f (f.key)}
            <td class="px-1"><Switch.Root size="sm" aria-label={f.label + " for " + g.name} bind:checked={g[f.key]} /></td>
          {/each}
          <td class="hidden px-1 tabular-nums sm:table-cell">{members.get(g.name)?.size ?? 0}</td>
          <td class="text-right">
            <Button
              variant="ghost"
              size="icon-sm"
              aria-label={"Remove group " + g.name}
              title="Remove the group; its models stay, without a group"
              onclick={() => removeGroup(draft, g.name)}><Trash2 /></Button
            >
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
  <div class="flex gap-2">
    <Input
      class="h-8 max-w-48"
      placeholder="New group"
      aria-label="New group name"
      bind:value={name}
      onkeydown={(e) => {
        if (e.key === "Enter") {
          e.preventDefault();
          add();
        }
      }}
    />
    <Button size="sm" variant="outline" disabled={!name.trim()} onclick={add}><Plus />Add</Button>
  </div>
</div>
