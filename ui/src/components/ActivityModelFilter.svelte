<script lang="ts">
  import { ChevronDown, ListFilter, Search } from "@lucide/svelte";
  import { Popover } from "bits-ui";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import { filterModelOptions, MODEL_GROUP_LOCAL, MODEL_GROUP_PEERS, type ModelOption } from "../lib/modelUtils";
  import type { RecordedActivityModel } from "../lib/types";
  import { models } from "../stores/api";

  interface Props {
    recordedModels: RecordedActivityModel[];
    selected: string[];
    onChange: (models: string[]) => void;
  }

  let { recordedModels, selected, onChange }: Props = $props();
  let query = $state("");
  const options = $derived.by(() => {
    const byID = new Map<string, ModelOption>();
    function add(id: string, peerID?: string, name?: string) {
      byID.set(id, {
        value: id,
        group: peerID ? MODEL_GROUP_PEERS : MODEL_GROUP_LOCAL,
        name: name && name !== id ? name : undefined,
      });
    }
    for (const id of selected) add(id);
    for (const model of recordedModels) add(model.id, model.peer_id);
    for (const model of $models) add(model.id, model.peerID, model.name);
    return [...byID.values()].sort((a, b) => a.value.localeCompare(b.value, undefined, { numeric: true }));
  });
  const matches = $derived(filterModelOptions(options, query));
  const groups = $derived([MODEL_GROUP_LOCAL, MODEL_GROUP_PEERS].map((label) => ({
    label,
    models: matches.filter((model) => model.group === label),
  })));

  function toggleModel(id: string, checked: boolean) {
    onChange(checked ? [...selected, id] : selected.filter((model) => model !== id));
  }
</script>

<Popover.Root onOpenChange={(open) => { if (!open) query = ""; }}>
  <Popover.Trigger>
    {#snippet child({ props })}
      <Button {...props} variant="outline" size="sm" aria-label="Filter activity by model">
        <ListFilter />
        {selected.length ? `${selected.length} selected` : "All models"}
        <ChevronDown class="opacity-60" />
      </Button>
    {/snippet}
  </Popover.Trigger>

  <Popover.Portal>
    <Popover.Content
      align="end"
      sideOffset={6}
      aria-label="Model filters"
      class="border-border bg-popover text-popover-foreground z-50 flex w-80 max-w-[calc(100vw-1.5rem)] flex-col overflow-hidden rounded-lg border shadow-md"
      style="max-height: min(24rem, var(--bits-floating-available-height, 24rem))"
    >
      <div class="border-border space-y-2 border-b p-2.5">
        <div class="relative">
          <Search class="text-muted-foreground pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2" />
          <Input type="search" bind:value={query} class="h-8 pl-8" placeholder="Search models…" aria-label="Search models" autocomplete="off" spellcheck={false} />
        </div>
        <div class="text-muted-foreground flex items-center justify-between pl-0.5 text-xs">
          <span>{selected.length ? `${selected.length} selected` : "All models"}</span>
          <Button variant="ghost" size="sm" class="h-6 px-2 text-xs" disabled={!selected.length} onclick={() => onChange([])}>
            Clear selection
          </Button>
        </div>
      </div>

      <div class="min-h-0 space-y-2 overflow-y-auto p-2">
        {#each groups as group (group.label)}
          {#if group.models.length}
            <fieldset class="min-w-0">
              <legend class="text-muted-foreground px-1.5 py-1 text-xs font-medium">{group.label}</legend>
              {#each group.models as model (model.value)}
                <label class="hover:bg-accent hover:text-accent-foreground flex cursor-pointer items-center gap-2 rounded-md px-1.5 py-1.5 text-sm">
                  <input
                    type="checkbox"
                    class="accent-primary size-3.5 shrink-0 dark:[color-scheme:dark]"
                    checked={selected.includes(model.value)}
                    onchange={(event) => toggleModel(model.value, event.currentTarget.checked)}
                  />
                  <span class="flex min-w-0 flex-1 items-baseline gap-1.5">
                    <span class="truncate" title={model.value}>{model.value}</span>
                    {#if model.name}
                      <span class="text-muted-foreground truncate text-xs" title={model.name}>{model.name}</span>
                    {/if}
                  </span>
                </label>
              {/each}
            </fieldset>
          {/if}
        {/each}
        {#if !matches.length}
          <p class="text-muted-foreground px-1.5 py-2 text-sm" role="status">
            {query.trim() ? "No models match your search." : "No models found."}
          </p>
        {/if}
      </div>
    </Popover.Content>
  </Popover.Portal>
</Popover.Root>
