<script lang="ts">
  import { Input } from "$lib/components/ui/input";
  import type { SettingsStore } from "$lib/managerSettingsStore.svelte";
  import RoutingPartCard from "./RoutingPartCard.svelte";
  import SettingsGroups from "./SettingsGroups.svelte";
  let { m }: { m: SettingsStore } = $props();
  const globalTTL = $derived(m.routing?.globalTTL ?? 0);
  const globalText = $derived(globalTTL > 0 ? `${globalTTL} s` : "never unload");
</script>

<RoutingPartCard {m} part="models" title={m.routingDraft?.use === "capacity" ? "Models" : "Models and groups"} confirm="Groups and idle unload times are written to the config.">
  {#if m.routingDraft}
    {#if m.routingDraft.use !== "capacity"}
      <SettingsGroups bind:draft={m.routingDraft} active={m.routingDraft.use === "group"} />
    {/if}
    <div class="min-w-0 space-y-2">
      <h5 class="font-medium">Models</h5>
      <div class="overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead class="text-muted-foreground">
            <tr>
              <th class="py-1 font-normal">Model</th>
              {#if m.routingDraft.use !== "capacity"}<th class="px-1 font-normal sm:px-2">Group</th>{/if}
              <th class="px-1 font-normal sm:px-2" title="Seconds without requests before the model is unloaded; 0 = never"
                >Idle (s)</th
              >
            </tr>
          </thead>
          <tbody class="divide-y">
            {#each m.routingDraft.rows as row (row.id)}
              <tr>
                <td class="py-1 font-mono break-all">{row.id}</td>
                {#if m.routingDraft.use !== "capacity"}<td class="px-1 sm:px-2">
                  <select
                    class="h-7 max-w-28 rounded-md border border-input bg-background px-1.5 text-xs sm:max-w-none"
                    aria-label={"Group of " + row.id}
                    bind:value={row.group}
                  >
                    <option value="">No group</option>
                    {#each m.routingDraft.groups as g (g.name)}<option value={g.name}>{g.name}</option>{/each}
                  </select>
                </td>{/if}
                <td class="px-1 sm:px-2">
                  <Input
                    class="h-7 w-20 text-xs sm:w-32"
                    type="number"
                    min="0"
                    step="1"
                    placeholder="Global"
                    aria-label={"Idle unload seconds for " + row.id}
                    value={row.ttl ?? ""}
                    oninput={(e) => {
                      const v = e.currentTarget.valueAsNumber;
                      row.ttl = Number.isNaN(v) ? null : v;
                    }}
                  />
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
      <p class="text-xs text-muted-foreground">
        Empty uses <code>globalTTL</code> ({globalText}); 0 keeps the model loaded.
      </p>
    </div>
  {/if}
</RoutingPartCard>
