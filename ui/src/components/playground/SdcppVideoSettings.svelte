<script lang="ts">
  import { models } from "../../stores/api";
  import { fileToDataUrl } from "../../lib/chatImages";
  import {
    fetchSdcppCapabilities,
    imageMedia, imageSections, sdcppDefault,
    sdcppMedia,
    sdcppSections,
    type SdcppCapabilities,
    type SdcppField,
    type SdcppFile,
    type SdcppLora,
    type SdcppMedia,
    type SdcppSettings,
  } from "../../lib/sdcppVideo";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import { Textarea } from "$lib/components/ui/textarea/index.js";
  import * as Select from "$lib/components/ui/select/index.js";
  import * as Dialog from "$lib/components/ui/dialog/index.js";
  import { ChevronRight, X } from "@lucide/svelte";

  interface Props {
    image?: boolean;
    open: boolean;
    model: string;
    settings: SdcppSettings;
    files: Record<string, SdcppFile[]>;
    loras: SdcppLora[];
    /** How many selections are still being read, and not in files yet. */
    reading: number;
  }

  let {
    image = false,
    open = $bindable(),
    model,
    settings = $bindable(),
    files = $bindable(),
    loras = $bindable(),
    reading = $bindable(),
  }: Props = $props();

  let loaded = $state<{ model: string; capabilities: SdcppCapabilities } | null>(null);
  let failed = $state<{ model: string; message: string } | null>(null);
  let loadingModel = $state<string | null>(null);
  let fileError = $state<string | null>(null);
  /** Changes on reset, to ignore the files selected before it. */
  let revision = 0;
  // A switch back to the same model starts a new upload session.
  let modelSession = 0;
  $effect(() => {
    void model;
    modelSession++;
    fileError = null;
  });

  let capabilities = $derived(loaded?.model === model ? loaded.capabilities : null);
  let loadError = $derived(failed?.model === model ? failed.message : null);
  let isLoading = $derived(loadingModel === model);
  let isReady = $derived($models.some((m) => (m.id === model || m.aliases?.includes(model)) && m.state === "ready"));
  let features = $derived(capabilities?.features_by_mode?.[image ? "img_gen" : "vid_gen"] ?? {});

  // Asking a model that is not running would start it, so that is left to the button.
  $effect(() => {
    if (open && isReady && !capabilities && !loadError && !isLoading) void loadCapabilities();
  });

  async function loadCapabilities() {
    const target = model;
    loadingModel = target;
    failed = null;
    try {
      loaded = { model: target, capabilities: await fetchSdcppCapabilities(target) };
    } catch (err) {
      failed = { model: target, message: err instanceof Error ? err.message : "Failed to load options" };
    } finally {
      if (loadingModel === target) loadingModel = null;
    }
  }

  function set(path: string, value: string | number | boolean | null | undefined) {
    const { [path]: _, ...rest } = settings;
    settings = value === null || value === undefined || value === "" ? rest : { ...rest, [path]: value };
  }

  const defaultLabel = (path: string) => {
    const value = sdcppDefault(capabilities, path, image ? "img_gen" : "vid_gen");
    return value === undefined ? "Default" : `Default (${value})`;
  };

  function choices(field: SdcppField): { value: string; label: string }[] {
    if (field.kind === "toggle") return [{ value: "true", label: "On" }, { value: "false", label: "Off" }];
    const names = field.choices?.(capabilities) ?? [];
    const current = settings[field.path];
    // Keeps a saved choice visible before the server's list is loaded.
    const all = typeof current === "string" && !names.includes(current) ? [current, ...names] : names;
    return all.map((name) => ({ value: name, label: name }));
  }

  function setChoice(field: SdcppField, value: string) {
    set(field.path, field.kind === "toggle" && value ? value === "true" : value);
  }

  async function addFiles(media: SdcppMedia, input: HTMLInputElement) {
    const picked = Array.from(input.files ?? []);
    input.value = "";
    fileError = null;
    if (picked.length === 0) return;
    const started = revision;
    const session = modelSession;
    reading++;
    try {
      const added = await Promise.all(picked.map(async (file) => ({ name: file.name, data: await fileToDataUrl(file) })));
      if (started !== revision || session !== modelSession) return;
      files = { ...files, [media.key]: media.multiple ? [...(files[media.key] ?? []), ...added] : added };
    } catch (err) {
      if (started === revision && session === modelSession) fileError = err instanceof Error ? err.message : "Failed to read file";
    } finally {
      if (started === revision) reading--;
    }
  }

  function removeFile(key: string, index: number) {
    files = { ...files, [key]: files[key].filter((_, i) => i !== index) };
  }

  function updateLora(index: number, change: Partial<SdcppLora>) {
    loras = loras.map((lora, i) => (i === index ? { ...lora, ...change } : lora));
  }

  function reset() {
    revision++;
    reading = 0;
    settings = {};
    files = {};
    loras = [];
    fileError = null;
  }
</script>

{#snippet heading(title: string, count: number, unsupported: boolean)}
  <summary class="flex cursor-pointer list-none items-center gap-2 py-2 font-medium [&::-webkit-details-marker]:hidden">
    <ChevronRight class="size-4 shrink-0 transition-transform group-open:rotate-90" />
    {title}
    {#if count > 0}<span class="text-xs font-normal text-muted-foreground">{count} set</span>{/if}
    {#if unsupported}<span class="text-xs font-normal text-muted-foreground">not supported by this model</span>{/if}
  </summary>
{/snippet}

{#snippet control(field: SdcppField)}
  <label class="flex min-w-0 flex-col justify-end gap-1">
    <span class="text-xs text-muted-foreground">{field.label}</span>
    {#if field.kind === "choice" || field.kind === "toggle"}
      {@const current = settings[field.path]}
      {@const options = choices(field)}
      <Select.Root
        type="single"
        value={current === undefined ? "" : String(current)}
        onValueChange={(v) => setChoice(field, v ?? "")}
      >
        <Select.Trigger class="h-8 w-full" aria-label={field.label}>
          <span class="truncate">{options.find((o) => o.value === String(current))?.label ?? defaultLabel(field.path)}</span>
        </Select.Trigger>
        <Select.Content>
          <Select.Item value="">{defaultLabel(field.path)}</Select.Item>
          {#each options as option (option.value)}
            <Select.Item value={option.value}>{option.label}</Select.Item>
          {/each}
        </Select.Content>
      </Select.Root>
    {:else if field.kind === "number"}
      <Input
        type="number"
        class="h-8"
        min={field.min}
        max={field.max}
        step={field.step ?? 1}
        placeholder={sdcppDefault(capabilities, field.path, image ? "img_gen" : "vid_gen") ?? "Default"}
        bind:value={() => settings[field.path] ?? null, (v) => set(field.path, v)}
      />
    {:else}
      <Input
        type="text"
        class="h-8"
        placeholder={field.kind === "list" ? "1.0, 0.5, 0" : (sdcppDefault(capabilities, field.path, image ? "img_gen" : "vid_gen") ?? "Default")}
        bind:value={() => settings[field.path] ?? "", (v) => set(field.path, v)}
      />
    {/if}
  </label>
{/snippet}

<Dialog.Root bind:open>
  <Dialog.Content class="max-h-[85dvh] grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-2xl">
    <Dialog.Header>
      <Dialog.Title>{image ? "Image" : "Video"} Settings</Dialog.Title>
      <Dialog.Description>Empty fields use the defaults of the server.</Dialog.Description>
    </Dialog.Header>

    <div class="-mx-4 min-h-0 overflow-y-auto px-4">
      {#if !capabilities}
        <div class="mb-2 flex flex-wrap items-center gap-2">
          <Button variant="outline" size="sm" onclick={loadCapabilities} disabled={!model || isLoading}>
            {isLoading ? "Loading..." : "Load options"}
          </Button>
          <span class="text-xs text-muted-foreground">
            Lists the server's samplers, formats, LoRAs and defaults{isReady ? "" : ". Starts the model"}.
          </span>
        </div>
        {#if loadError}
          <p class="mb-2 text-xs text-red-500 [overflow-wrap:anywhere]" role="alert">{loadError}</p>
        {/if}
      {/if}

      <label class="mb-2 flex flex-col gap-1">
        <span class="text-xs text-muted-foreground">Negative prompt</span>
        <Textarea
          class="max-h-32 resize-none overflow-y-auto"
          rows={2}
          placeholder="Elements to avoid..."
          bind:value={() => String(settings.negative_prompt ?? ""), (v) => set("negative_prompt", v)}
        />
      </label>

      <div class="divide-y divide-border">
        {#each (image ? imageSections : sdcppSections) as section, i (section.title)}
          {@const count = section.fields.filter((f) => settings[f.path] !== undefined).length}
          <details class="group" open={i < 2}>
            {@render heading(section.title, count, !!section.feature && features[section.feature] === false)}
            <div class="grid grid-cols-2 gap-3 pb-3 md:grid-cols-3">
              {#each section.fields as field (field.path)}
                {@render control(field)}
              {/each}
            </div>
          </details>

          {#if i === 1}
            <details class="group">
              {@render heading(image ? "Image inputs" : "Images, video and audio", Object.values(files).flat().length, false)}
              <div class="grid gap-3 pb-3 md:grid-cols-2">
                {#each (image ? imageMedia : sdcppMedia) as media (media.key)}
                  {@const added = files[media.key] ?? []}
                  <div class="flex min-w-0 flex-col gap-1">
                    <span class="text-xs text-muted-foreground">
                      {media.label}{features[media.key] === false ? " (not supported by this model)" : ""}
                    </span>
                    {#each added as file, index (index)}
                      <div class="flex items-center gap-2">
                        {#if file.data.startsWith("data:image/")}
                          <img src={file.data} alt="" class="size-8 shrink-0 rounded object-cover" />
                        {/if}
                        <span class="min-w-0 flex-1 truncate">{file.name}</span>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          onclick={() => removeFile(media.key, index)}
                          aria-label="Remove {file.name}"
                        >
                          <X />
                        </Button>
                      </div>
                    {/each}
                    {#if media.multiple || added.length === 0}
                      <input
                        type="file"
                        class="border-input text-muted-foreground file:text-foreground h-8 w-full min-w-0 rounded-lg border px-2.5 py-1 text-sm file:mr-2 file:border-0 file:bg-transparent file:font-medium disabled:cursor-not-allowed disabled:opacity-50"
                        accept={media.accept}
                        multiple={media.multiple}
                        disabled={features[media.key] === false}
                        aria-label={media.label}
                        onchange={(e) => addFiles(media, e.currentTarget)}
                      />
                    {/if}
                  </div>
                {/each}
                {#if !image}
                  {@render control({ path: "vace_strength", label: "VACE strength", kind: "number", min: 0, step: 0.1 })}
                {/if}
              </div>
              {#if fileError}<p class="pb-3 text-xs text-red-500" role="alert">{fileError}</p>{/if}
            </details>

            <details class="group">
              {@render heading("LoRAs", loras.length, features.lora === false)}
              <div class="flex flex-col gap-2 pb-3">
                {#if !capabilities}
                  <p class="text-xs text-muted-foreground">Load the options to choose from the server's LoRAs.</p>
                {:else if !capabilities.loras?.length}
                  <p class="text-xs text-muted-foreground">The server has no LoRAs.</p>
                {:else}
                  <Select.Root
                    type="single"
                    value=""
                    onValueChange={(path) => {
                      if (path) loras = [...loras, { path, multiplier: 1, is_high_noise: false }];
                    }}
                  >
                    <Select.Trigger class="h-8 w-full" aria-label="Add a LoRA">Add a LoRA...</Select.Trigger>
                    <Select.Content>
                      {#each capabilities.loras as lora (lora.path)}
                        <Select.Item value={lora.path}>{lora.name}</Select.Item>
                      {/each}
                    </Select.Content>
                  </Select.Root>
                {/if}
                {#each loras as lora, index (index)}
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="min-w-0 flex-1 truncate">
                      {capabilities?.loras?.find((l) => l.path === lora.path)?.name ?? lora.path}
                    </span>
                    <Input
                      type="number"
                      class="h-7 w-20"
                      step="0.1"
                      aria-label="LoRA strength"
                      bind:value={() => lora.multiplier, (v) => updateLora(index, { multiplier: v ?? 0 })}
                    />
                    {#if !image}<label class="flex items-center gap-1 text-xs text-muted-foreground">
                      <input
                        type="checkbox"
                        checked={lora.is_high_noise}
                        onchange={(e) => updateLora(index, { is_high_noise: e.currentTarget.checked })}
                      />
                      high-noise
                    </label>{/if}
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      onclick={() => (loras = loras.filter((_, i) => i !== index))}
                      aria-label="Remove LoRA"
                    >
                      <X />
                    </Button>
                  </div>
                {/each}
              </div>
            </details>
          {/if}
        {/each}
      </div>
    </div>

    <Dialog.Footer class="flex-row justify-end">
      <Button variant="outline" onclick={reset}>Reset</Button>
      <Button onclick={() => (open = false)}>Done</Button>
    </Dialog.Footer>
  </Dialog.Content>
</Dialog.Root>
