<script lang="ts">
  import { untrack } from "svelte";
  import * as Dialog from "$lib/components/ui/dialog";
  import { Button } from "$lib/components/ui/button";
  import { Input } from "$lib/components/ui/input";
  import { useManager } from "$lib/managerStore.svelte";
  import { changedFields, labels, displayValue, sections, type EditForm, type EditReview } from "$lib/modelEditor";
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
              <strong class="col-span-2">{labels[key]}</strong>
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
            <p>These GPU copies have different saved values: {form.divergent.map((key) => labels[key] ?? key).join(", ")}.</p>
            <label class="mt-2 flex items-start gap-2"><input type="checkbox" bind:checked={confirmDivergent} />Apply the reviewed shared changes to every copy, including those different values.</label>
          </div>
        {/if}
        {#each sections as [title, keys]}
          <fieldset disabled={m.loading} class="grid min-w-0 grid-cols-1 gap-3 border-t pt-3 sm:grid-cols-2">
            <legend class="pr-3 font-semibold">{title}</legend>
            {#each keys as key}
              {#if key in form.values}
                <label class={["grid min-w-0 gap-1 text-xs", key === "projector" && "sm:col-span-2"]}>
                  {labels[key]}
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
                </label>
              {/if}
            {/each}
            {#if title === "Routing and limits"}
              <p class="text-xs text-muted-foreground sm:col-span-2">Idle timeout uses −1 for the global setting and 0 to keep the model loaded.</p>
            {:else if title === "Startup flags"}
              <p class="text-xs text-muted-foreground sm:col-span-2">Only unambiguous llama-server flags are editable. Shared macros and other environment variables stay unchanged.</p>
            {/if}
          </fieldset>
        {/each}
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
