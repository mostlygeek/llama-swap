<script lang="ts">
  import { Input } from "$lib/components/ui/input";
  import { Textarea } from "$lib/components/ui/textarea";
  import { ChevronRight } from "@lucide/svelte";
  import { clampDefaultContext, kvTypes, type Draft } from "$lib/managerSettings";
  let { templates = $bindable(), groups, capacity = false }: { templates: Draft["templates"]; groups: string[]; capacity?: boolean } = $props();
</script>

<section class="space-y-3">
  <div class="flex items-center justify-between gap-2">
    <h5 class="font-medium">Templates</h5>
  </div>
  <p class="text-xs text-muted-foreground">
    Add or remove templates and edit launch commands in the configuration file.
  </p>
  {#each templates as t (t)}
    <details class="group rounded-lg border">
      <summary class="flex cursor-pointer flex-wrap items-center gap-2 p-3 text-sm">
        <ChevronRight class="size-4 group-open:rotate-90" />
        <strong class="font-medium wrap-anywhere">{t.name || "New template"}</strong>
        <span class="ml-auto text-xs text-muted-foreground">Automatic context{!capacity ? ` · ${t.group}` : ""}</span>
      </summary>
      <div class="grid min-w-0 gap-3 border-t p-3">
        <div class="grid gap-3 sm:grid-cols-2">
          <label>Template name<Input readonly maxlength={32} bind:value={t.name} /></label>
          {#if !capacity}<label>
            Group<select
              class="h-8 min-w-0 rounded-lg border border-input bg-background px-2 text-sm"
              required
              bind:value={t.group}
            >
              {#each groups as group}<option value={group}>{group}</option>{/each}
            </select>
          </label>{/if}
        </div>
        <label>
          Command (cmd)<Textarea
            class="font-mono text-xs md:text-xs"
            rows={3} readonly
            required
            spellcheck={false}
            bind:value={t.cmd}
          />
        </label>
        <div class="grid gap-3 sm:grid-cols-3">
          <label>TTL (seconds)<Input type="number" required min="0" bind:value={t.ttl} /></label>
          <div class="grid gap-1.5 text-xs">Automatic context<span class="text-muted-foreground">Chosen from the model and available GPU memory.</span></div>
          <label>Max context<Input type="number" required min="512" bind:value={t.maxCtx} oninput={() => clampDefaultContext(t)} /></label>
        </div>
        <fieldset>
          <legend class="mb-2 text-xs">KV types</legend>
          <div class="flex flex-wrap gap-3">
            {#each kvTypes as kv}
              <label class="flex items-center gap-1.5 font-mono text-xs">
                <input
                  type="checkbox"
                  class="accent-primary"
                  checked={t.kvTypes.includes(kv)}
                  onchange={(e) =>
                    (t.kvTypes = e.currentTarget.checked ? [...t.kvTypes, kv] : t.kvTypes.filter((v) => v !== kv))}
                />{kv}
              </label>
            {/each}
          </div>
        </fieldset>
      </div>
    </details>
  {/each}
</section>

<style>
  label:not(.flex) {
    display: grid;
    min-width: 0;
    gap: 0.25rem;
    font-size: 0.75rem;
  }
</style>
