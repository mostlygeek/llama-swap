<script lang="ts">
  import { untrack } from "svelte";
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import {
    changedFields,
    displayValue,
    fieldChoices,
    fieldLabel,
    hasPlacement,
    placement,
    placementGpus,
    sections,
    type EditForm,
    type EditReview,
  } from "$lib/modelEditor";
  import Message from "./Message.svelte";

  let { form }: { form: EditForm } = $props();
  const m = useManager();
  let draft = $state(untrack(() => ({ ...form.values })));
  const changes = $derived(changedFields(form.values, draft));
  const count = $derived(Object.keys(changes).length);
  let review = $state<EditReview>();
  let confirmDivergent = $state(false);
  function close() {
    if (!m.loading && (!count || confirm("Discard unsaved changes?"))) {
      m.error = "";
      m.editor = undefined;
    }
  }
</script>

<Dialog.Root open={true} onOpenChange={(open) => { if (!open) close(); }}>
  <Dialog.Content class="max-h-[90dvh] grid-rows-[auto_minmax(0,1fr)_auto] sm:max-w-2xl">
    <Dialog.Header class="pr-6">
      <Dialog.Title>{review ? "Review changes" : "Edit model"}</Dialog.Title>
      <Dialog.Description class="font-mono wrap-anywhere">{form.id}</Dialog.Description>
    </Dialog.Header>
    <div class="space-y-4 overflow-y-auto px-1 pb-1">
      {#if review}
        <div class="divide-y rounded-lg border">
          {#each Object.entries(changes) as [key, value]}
            <div class="grid grid-cols-2 gap-2 p-3 wrap-anywhere">
              <strong class="col-span-2 wrap-anywhere">{fieldLabel(key)}</strong>
              <del class="text-muted-foreground">{displayValue(key, form.values[key])}</del>
              <ins class="font-medium no-underline">{displayValue(key, value)}</ins>
            </div>
          {/each}
        </div>
        {#if review.memory}
          {@const mem = review.memory}
          <div class="rounded-md bg-muted p-3">
            <strong>Estimated memory · {mem.fit === "no" ? "Exceeds limits" : mem.fit}</strong>
            <p>{mem.vram.toLocaleString("en-US")} MiB VRAM · {mem.ram.toLocaleString("en-US")} MiB RAM</p>
            {#if mem.train && mem.ctx > mem.train}<p>Context exceeds the training length of {mem.train} tokens.</p>{/if}
          </div>
        {:else if review.memory === null}
          <p>Memory estimate unavailable. Check hardware limits before loading.</p>
        {/if}
        {#if review.memory !== undefined}<p>Review any manual capacity reservations in Settings after saving.</p>{/if}
        <p class="text-muted-foreground">The task waits until no models are loaded and no requests are active, then backs up the configuration and reloads it. You can cancel while waiting.</p>
      {:else}
        {#if form.divergent?.length}
          <div class="rounded-md border border-amber-500 p-3 text-sm" role="alert">
            <p>These GPU copies have different saved values: {form.divergent.map(fieldLabel).join(", ")}.</p>
            <label class="mt-2 flex items-start gap-2"><input type="checkbox" bind:checked={confirmDivergent} />Apply the reviewed shared changes to every copy, including those different values.</label>
          </div>
        {/if}
        {#each sections as [title, keys]}
          <fieldset disabled={m.loading} class="grid min-w-0 grid-cols-1 gap-3 border-t pt-3 sm:grid-cols-2">
            <legend class="pr-3 font-semibold">{title}</legend>
            {#each keys as key}
              {#if key in form.values}
                {#if key === "context"}
                  <div class="flex items-end gap-2">
                    <label class="grid min-w-0 flex-1 gap-1 text-xs">{fieldLabel(key)}<Input bind:value={draft[key]} placeholder="Default" /></label>
                    <Button type="button" variant="outline" disabled={m.loading} onclick={() => m.calculateEditContext(changes, (context, singleMiB) => { draft[key] = String(context); if (singleMiB !== undefined && placement.single in draft) draft[placement.single] = String(singleMiB); })}>Calculate</Button>
                  </div>
                {:else}
                <label class={["grid min-w-0 gap-1 text-xs", key === "projector" && "sm:col-span-2"]}>
                  {fieldLabel(key)}
                  {#if form.choices[key]}
                    <select class="h-9 w-full min-w-0 rounded-md border bg-background px-2 text-sm" bind:value={draft[key]}>
                      {#if !form.choices[key].includes(form.values[key])}
                        <option value={form.values[key]}>{displayValue(key, form.values[key])}</option>
                      {/if}
                      {#each form.choices[key] as option}
                        <option value={option}>{displayValue(key, option)}</option>
                      {/each}
                    </select>
                  {:else}
                    <Input bind:value={draft[key]} placeholder="Default" />
                  {/if}
                  {#if key === "aliases"}<span class="text-muted-foreground">Aliases route to the same process, so clients can keep their existing model names.</span>{/if}
                  {#if key === "reasoningOffAliases"}<span class="text-muted-foreground">Each name must also appear in Aliases. It sets chat_template_kwargs.enable_thinking to false for that request.</span>{/if}
                </label>
                {/if}
              {/if}
            {/each}
            {#if title === "Routing and limits"}
              <p class="text-xs text-muted-foreground sm:col-span-2">Idle timeout uses −1 for the global setting and 0 to keep the model loaded.</p>
            {:else if title === "Startup flags"}
              <p class="text-xs text-muted-foreground sm:col-span-2">Only unambiguous llama-server flags are editable. Shared macros and other environment variables stay unchanged.</p>
            {/if}
          </fieldset>
        {/each}
        {#if hasPlacement(form.values)}
          <fieldset disabled={m.loading} class="placement grid min-w-0 gap-3" aria-describedby="placement-help">
            <legend class="placement-legend">GPU placement</legend>
            <p id="placement-help" class="placement-help">
              A single copy runs on one GPU. With two copies enabled, another request can start a second copy on an empty GPU. A split model uses several GPUs together. Set a GPU to 0 MiB to exclude it.
            </p>
            {#if placement.policyMode in form.values}
              <label class="placement-row grid min-w-0 gap-1">
                <span>{fieldLabel(placement.policyMode)}</span>
                <select class="placement-select" bind:value={draft[placement.policyMode]}>
                  {#each fieldChoices(placement.policyMode, form.choices) ?? [] as option}
                    <option value={option}>{displayValue(placement.policyMode, option)}</option>
                  {/each}
                </select>
                <span class="placement-hint">Saved with model settings; the runtime selector applies changes without moving a resident.</span>
              </label>
            {/if}
            {#if placement.policyGpus in form.values}
              <label class="placement-row grid min-w-0 gap-1">
                <span>{fieldLabel(placement.policyGpus)}</span>
                <Input class="placement-input" bind:value={draft[placement.policyGpus]} placeholder="GPU-…" />
                <span class="placement-hint">Use the complete configured split GPU set for split mode.</span>
              </label>
            {/if}
            {#if placement.single in form.values}
              <label class="placement-row grid min-w-0 gap-1">
                <span>{fieldLabel(placement.single)}</span>
                <span class="flex min-w-0 items-center gap-2">
                  <Input class="placement-input" type="text" inputmode="numeric" pattern="[0-9]*" bind:value={draft[placement.single]} />
                  <span class="placement-unit">MiB</span>
                </span>
                <span class="placement-hint">0 disables single-GPU placement.</span>
              </label>
            {/if}
            <div class="grid min-w-0 gap-3 sm:grid-cols-2">
              {#if placement.replicas in form.values}
                <label class="placement-row grid min-w-0 gap-1">
                  <span>{fieldLabel(placement.replicas)}</span>
                  <select class="placement-select" bind:value={draft[placement.replicas]}>
                    {#if !(fieldChoices(placement.replicas, form.choices) ?? []).includes(form.values[placement.replicas])}
                      <option value={form.values[placement.replicas]}>{displayValue(placement.replicas, form.values[placement.replicas])}</option>
                    {/if}
                    {#each fieldChoices(placement.replicas, form.choices) ?? [] as option}
                      <option value={option}>{displayValue(placement.replicas, option)}</option>
                    {/each}
                  </select>
                  <span class="placement-hint">A second copy waits for an idle GPU.</span>
                </label>
              {/if}
              {#if placement.protected in form.values}
                <label class="placement-row grid min-w-0 gap-1">
                  <span>{fieldLabel(placement.protected)}</span>
                  <select class="placement-select" bind:value={draft[placement.protected]}>
                    {#if !(fieldChoices(placement.protected, form.choices) ?? []).includes(form.values[placement.protected])}
                      <option value={form.values[placement.protected]}>{displayValue(placement.protected, form.values[placement.protected])}</option>
                    {/if}
                    {#each fieldChoices(placement.protected, form.choices) ?? [] as option}
                      <option value={option}>{displayValue(placement.protected, option)}</option>
                    {/each}
                  </select>
                  <span class="placement-hint">Protected models skip automatic eviction and idle unload.</span>
                </label>
              {/if}
            </div>
            {#if placementGpus(form.values).length}
              <div class="grid min-w-0 gap-2">
                <span class="placement-heading">Split memory per GPU</span>
                {#each placementGpus(form.values) as gpu}
                  {@const key = placement.split + gpu}
                  <label class="placement-row placement-gpu grid min-w-0 gap-1">
                    <span class="placement-uuid">{fieldLabel(key)}</span>
                    <span class="flex min-w-0 items-center gap-2">
                      <Input class="placement-input" type="text" inputmode="numeric" pattern="[0-9]*" bind:value={draft[key]} />
                      <span class="placement-unit">MiB</span>
                    </span>
                  </label>
                {/each}
                <span class="placement-hint">0 means this GPU does not participate in the distributed instance.</span>
              </div>
            {/if}
          </fieldset>
        {/if}
      {/if}
    </div>
    <div class="space-y-2 border-t pt-3">
      <Message />
      <div class="flex flex-wrap justify-end gap-2">
        {#if review}
          <Button variant="outline" disabled={m.loading} onclick={() => { review = undefined; m.error = ""; }}>Back</Button>
          <Button disabled={m.loading} onclick={() => m.applyEdit(changes, review!.preview, confirmDivergent)}>Save when idle</Button>
        {:else}
          <Button variant="ghost" disabled={m.loading || !count} onclick={() => { draft = { ...form.values }; m.error = ""; }}>Reset</Button>
          <Button variant="outline" disabled={m.loading} onclick={close}>Cancel</Button>
          <Button disabled={m.loading || !count || !!form.divergent?.length && !confirmDivergent} onclick={() => m.reviewEdit(changes, confirmDivergent, (r) => review = r)}>Review changes ({count})</Button>
        {/if}
      </div>
    </div>
  </Dialog.Content>
</Dialog.Root>

<style>
  .placement {
    --placement-ink: #f4f4ec;
    --placement-muted: #a6a69c;
    --placement-line: #33342e;
    --placement-accent: #00e676;
    background: #0b0c0a;
    color: var(--placement-ink);
    color-scheme: dark;
    border: 1px solid var(--placement-line);
    border-radius: 0;
    padding: 0.75rem;
    font-family: "IBM Plex Mono", ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-variant-numeric: tabular-nums;
    font-size: 0.75rem;
    line-height: 1.5;
  }

  .placement-legend {
    padding: 0 0.5rem;
    font-weight: 600;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .placement-help {
    color: var(--placement-muted);
    max-width: 68ch;
  }

  .placement-heading {
    font-weight: 600;
    letter-spacing: 0.04em;
    text-transform: uppercase;
  }

  .placement-row {
    border-top: 1px solid var(--placement-line);
    padding-top: 0.5rem;
  }

  .placement-gpu {
    gap: 0.25rem;
  }

  .placement-uuid {
    overflow-wrap: anywhere;
    word-break: break-all;
    color: var(--placement-ink);
  }

  .placement-hint {
    color: var(--placement-muted);
    font-size: 0.6875rem;
  }

  .placement-unit {
    color: var(--placement-muted);
    flex: none;
    font-size: 0.6875rem;
    text-transform: uppercase;
    letter-spacing: 0.04em;
  }

  .placement select {
    width: 100%;
    min-width: 0;
    height: 2.25rem;
    padding: 0 0.5rem;
    color: var(--placement-ink);
    background: #0b0c0a;
    border: 1px solid var(--placement-line);
    border-radius: 0;
    font: inherit;
  }

  .placement :global(.placement-input) {
    width: 100%;
    min-width: 0;
    height: 2.25rem;
    color: var(--placement-ink);
    background: #0b0c0a;
    border: 1px solid var(--placement-line);
    border-radius: 0;
    font: inherit;
    font-variant-numeric: tabular-nums;
    box-shadow: none;
  }

  .placement select:focus-visible,
  .placement :global(.placement-input):focus-visible {
    outline: 1px solid var(--placement-accent);
    outline-offset: 1px;
    border-color: var(--placement-accent);
    box-shadow: none;
  }

  .placement :global(.placement-input)::placeholder {
    color: var(--placement-muted);
  }
</style>
