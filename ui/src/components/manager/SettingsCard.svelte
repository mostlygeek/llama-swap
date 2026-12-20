<script lang="ts">
  import { onMount } from "svelte";
  import { KeyRound, LoaderCircle, Lock } from "@lucide/svelte";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import * as Dialog from "$lib/components/ui/dialog";
  import { provideManagerSession } from "$lib/managerSession.svelte";
  import { SettingsStore } from "$lib/managerSettingsStore.svelte";
  import LoginDialog from "./LoginDialog.svelte";
  import MemoryLimit from "./MemoryLimit.svelte";
  import SettingsDisks from "./SettingsDisks.svelte";
  import SettingsTemplates from "./SettingsTemplates.svelte";
  import ModelsCard from "./ModelsCard.svelte";
  import RouterCard from "./RouterCard.svelte";
  import StartupFlags from "./StartupFlags.svelte";
  import Message from "./Message.svelte";
  import StoragePanel from "./StoragePanel.svelte";

  const m = new SettingsStore();
  provideManagerSession(m);
  onMount(() => m.mount());
</script>

<div class="grid min-w-0 items-start gap-4 xl:grid-cols-2">
<div class="grid min-w-0 gap-4">
<section class="min-w-0 space-y-3 rounded-lg border p-4 text-sm" aria-labelledby="manager-settings-title">
  <header class="flex items-center justify-between gap-3">
    <h4 id="manager-settings-title" class="text-sm font-semibold text-muted-foreground">Model Manager</h4>
    {#if m.response}
      <Button variant="ghost" size="sm" disabled={m.loading} onclick={() => m.lock()}><Lock />Lock</Button>
    {:else if m.loading}<LoaderCircle class="size-4 animate-spin" aria-label="Loading settings" />
    {:else if !m.disabled}
      <Button variant="outline" size="sm" onclick={() => (m.login = true)}><KeyRound />Sign in</Button>
    {/if}
  </header>
  {#if m.response && m.draft}
    <form
      class="space-y-4"
      onsubmit={(e) => {
        e.preventDefault();
        if (m.dirty && !m.invalid) m.confirming = true;
      }}
    >
      <fieldset disabled={m.loading || m.waiting} class="min-w-0 divide-y border-y disabled:opacity-70">
        <section class="space-y-3 py-4">
          <h5 class="font-medium">Memory limits</h5>
          <div class="grid min-w-0 gap-4 sm:grid-cols-2">
            <MemoryLimit
              name="VRAM"
              bind:value={m.draft.vramGiB}
              detected={m.response.detected?.vramGiB}
              device={m.response.detected?.gpu}
            />
            {#if (m.response.detected?.gpus?.length ?? 0) > 1}
              <div class="min-w-0 space-y-1 text-xs">
                <p class="font-medium">Detected GPUs</p>
                {#each m.response.detected?.gpus ?? [] as gpu (gpu.uuid)}
                  <p title={gpu.uuid} class="flex justify-between gap-2"><span>GPU{gpu.index} · {gpu.name}</span><span>{(gpu.vramMiB / 1024).toFixed(1)} GiB</span></p>
                {/each}
                <p class="border-t pt-1 font-medium">Total: {((m.response.detected?.gpus ?? []).reduce((n, gpu) => n + gpu.vramMiB, 0) / 1024).toFixed(1)} GiB</p>
                <p class="text-muted-foreground">The configured limit applies to each GPU. A model must fit on one card; total VRAM is not one combined pool.</p>
              </div>
            {/if}
            <MemoryLimit name="RAM" bind:value={m.draft.ramGiB} detected={m.response.detected?.ramGiB} />
            <p class="text-xs text-muted-foreground sm:col-span-2">Container RAM limit: {(m.response.detected?.ramGiB ?? 0).toFixed(1)} GiB detected; {(m.response.detected?.ramUsedGiB ?? 0).toFixed(1)} GiB used, including {(m.response.detected?.ramCacheGiB ?? 0).toFixed(1)} GiB reclaimable cache.</p>
          </div>
        </section>
        <div class="space-y-4 py-4">
          <label class="flex flex-wrap items-center justify-between gap-2">
            Free-space margin (%)
            <Input
              type="number"
              class="w-24"
              min="0"
              max="100"
              step="any"
              required
              bind:value={m.draft.freeMarginPercent}
            />
          </label>
          {#if m.draft.freeMarginPercent === 0}
            <p role="alert" class="text-xs text-amber-700">A 0% free-space margin lets downloads fill the disk.</p>
          {/if}
          <label class="flex flex-wrap items-center justify-between gap-2">
            Download limit (MB/s; 0 = unlimited)
            <Input type="number" class="w-28" min="0" max="10000" step="0.1" required bind:value={m.draft.downloadLimitMBps} />
          </label>
          <div class="text-xs text-muted-foreground">Reserved free space per detected mount:
            {#each (m.response.mounts ?? []).filter((mount) => m.draft!.dirs.some((dir) => dir.path === mount.path || dir.path.startsWith(mount.path.replace(/\/$/, "") + "/"))) as mount (mount.path)}
              <span class="ml-1">{mount.path}: {((mount.totalBytes * m.draft.freeMarginPercent / 100) / 1e9).toFixed(1)} GB</span>
            {/each}
          </div>
          <SettingsDisks bind:dirs={m.draft.dirs} mounts={m.response.mounts ?? []} />
        </div>
      </fieldset>
      {#if m.waiting}
        <p role="status" class="flex items-center gap-2">
          <LoaderCircle class="size-4 shrink-0 animate-spin" />{m.task?.message || "Waiting for settings update…"}
        </p>
        {#if m.routing?.running?.length}<p>Loaded models block the reload: {m.routing.running.join(", ")}</p><Button size="sm" variant="outline" disabled={m.loading} onclick={() => m.unloadAndContinue()}>Unload models and continue</Button>{/if}
      {:else}
        {#if m.invalid}<p class="text-destructive" role="alert">{m.invalid}</p>{/if}
        <div class="flex flex-wrap items-center gap-2">
          {#if m.dirty}<span class="text-xs text-muted-foreground">Unsaved changes</span>{/if}
          <Button class="ml-auto" variant="outline" disabled={!m.dirty || m.loading} onclick={() => m.discard()}>
            Discard
          </Button>
          <Button type="submit" disabled={!m.dirty || m.loading || !!m.invalid}>Save</Button>
        </div>
      {/if}
    </form>
  {/if}
  {#if !m.login && (m.scope === "settings" || !m.routing)}<Message />{/if}
</section>
</div>
{#if m.routing && m.routingDraft}
  <ModelsCard {m} />
  <RouterCard {m} />
{/if}
</div>
<StoragePanel {m} />
{#if m.response && m.draft}
  <section class="min-w-0 space-y-3 rounded-lg border p-4 text-sm" aria-label="Advanced Model Manager settings">
    <h4 class="text-sm font-semibold text-muted-foreground">Advanced</h4>
    <fieldset disabled={m.loading || m.waiting} class="space-y-4 disabled:opacity-70">
      <SettingsTemplates bind:templates={m.draft.templates} groups={m.response.groups ?? []} capacity={m.routing?.use === "capacity"} />
      <label class="grid gap-1.5 border-t pt-3">
        Allowed extra flags
        <Input class="font-mono" readonly placeholder="--reasoning, --temp" bind:value={m.draft.flags} />
        <span class="text-xs text-muted-foreground">Edit allowed flags in the configuration file.</span>
      </label>
      {#if m.response.startup}<StartupFlags startup={m.response.startup} />{/if}
    </fieldset>
    {#if m.dirty}<p class="text-xs text-muted-foreground">Save these advanced changes with the Model Manager Save button above.</p>{/if}
  </section>
{/if}
{#if m.login}<LoginDialog />{/if}
<Dialog.Root bind:open={m.confirming}>
  <Dialog.Content>
    <Dialog.Header>
      <Dialog.Title>Save Model Manager settings?</Dialog.Title>
      <Dialog.Description>llama-swap reloads its config when no model is loaded. A backup is kept.</Dialog.Description>
    </Dialog.Header>
    <Dialog.Footer>
      <Button variant="outline" onclick={() => (m.confirming = false)}>Cancel</Button>
      <Button disabled={m.loading || m.waiting || !m.dirty || !!m.invalid} onclick={() => m.save()}>
        Confirm save
      </Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>
