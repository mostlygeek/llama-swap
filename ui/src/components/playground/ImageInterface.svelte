<script lang="ts">
  import { onMount } from "svelte";
  import { GenerationJobNotFoundError } from "../../lib/videoApi";
  import NativeSettings from "./SdcppSettings.svelte";
  import { buildSdcppRequest, createSdcppImage, waitForSdcppImages, cancelSdcppJob, type SdcppSettings, type SdcppFile, type SdcppLora } from "../../lib/sdcpp";
  import type { GenerationJob } from "../../lib/types";
  import { hasListedModels } from "../../stores/api";
  import { persistentStore } from "../../stores/persistent";
  import { createPlaygroundInterface } from "../../lib/playgroundInterface";
  import { generateImage } from "../../lib/imageApi";
  import { generateSdImage, fetchSdLoras } from "../../lib/sdApi";
  import { playgroundStores } from "../../stores/playgroundActivity";
  import ModelSelector from "./ModelSelector.svelte";
  import ExpandableTextarea from "./ExpandableTextarea.svelte";
  import EmptyState from "../EmptyState.svelte";
  import type { ImageApiMode, SdApiLora, SdApiLoraRef } from "../../lib/types";
  import { isSubmitEnter } from "../../lib/ime";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import { Textarea } from "$lib/components/ui/textarea/index.js";
  import * as Select from "$lib/components/ui/select/index.js";
  import * as Dialog from "$lib/components/ui/dialog/index.js";
  import { Download, X } from "@lucide/svelte";

  const iface = createPlaygroundInterface("playground-image-model", playgroundStores.imageGenerating);
  const selectedModelStore = iface.selectedModel;
  const busyStore = iface.busy;
  const error = iface.error;
  const selectedSizeStore = persistentStore<string>("playground-image-size", "1024x1024");
  const apiModeStore = persistentStore<ImageApiMode>("playground-image-api-mode", "openai");

  const nativeStore = persistentStore<Record<string, SdcppSettings>>("playground-image-sdcpp", {});
  let settings = $derived($nativeStore[$selectedModelStore] ?? {});
  let files = $state.raw<Record<string, SdcppFile[]>>({});
  let loras = $state.raw<SdcppLora[]>([]);
  let reading = $state(0);
  let job = $state<GenerationJob>();
  const savedJobStore = persistentStore<string | null>("playground-image-job", null);
  let savedJob = $derived(typeof $savedJobStore === "string" ? $savedJobStore : null);
  let isSdcpp = $derived($apiModeStore === "sdcpp");
  let size = $derived(settings.width || settings.height
    ? `${settings.width ?? "auto"}x${settings.height ?? "auto"}`
    : "Default size");
  let changes = $derived(Object.keys(settings).length + Object.values(files).flat().length + loras.length);

  function setSize(value: string) {
    if (!isSdcpp) {
      $selectedSizeStore = value;
      return;
    }
    const { width: _width, height: _height, ...rest } = settings;
    const [width, height] = value.split("x").map(Number);
    saveSettings(value === "default" ? rest : { ...rest, width, height });
  }

  $effect(() => {
    void $selectedModelStore;
    loras = [];
    files = {};
  });

  function saveSettings(value: SdcppSettings) {
    $nativeStore = { ...$nativeStore, [$selectedModelStore]: value };
  }

  // SDAPI persistent settings
  const sdNegativePromptStore = persistentStore<string>("playground-sdapi-negative-prompt", "");
  const sdStepsStore = persistentStore<number>("playground-sdapi-steps", 20);
  const sdCfgScaleStore = persistentStore<number>("playground-sdapi-cfg-scale", 7);
  const sdSeedStore = persistentStore<number>("playground-sdapi-seed", -1);
  const sdSamplerStore = persistentStore<string>("playground-sdapi-sampler", "");
  const sdSchedulerStore = persistentStore<string>("playground-sdapi-scheduler", "");
  const sdBatchSizeStore = persistentStore<number>("playground-sdapi-batch-size", 1);

  let prompt = $state("");
  let isGenerating = $derived($busyStore);
  let generatedImages = $state<string[]>([]);
  let showFullscreen = $state(false);
  let fullscreenIndex = $state(0);
  let showSettings = $state(false);
  let showNativeSettings = $state(false);

  // SDAPI lora state
  let availableLoras = $state<SdApiLora[]>([]);
  let selectedLoras = $state<SdApiLoraRef[]>([]);
  let isLoadingLoras = $state(false);
  let lorasLoaded = $state(false);
  let loraError = $state<string | null>(null);

  let isSdapi = $derived($apiModeStore === "sdapi");

  async function loadLoras() {
    if (!$selectedModelStore || isLoadingLoras) return;
    isLoadingLoras = true;
    loraError = null;
    try {
      const loras = await fetchSdLoras($selectedModelStore);
      availableLoras = loras;
      lorasLoaded = true;
    } catch (err) {
      availableLoras = [];
      loraError = err instanceof Error ? err.message : "Failed to load LoRAs";
      lorasLoaded = false;
    } finally {
      isLoadingLoras = false;
    }
  }

  function removeLora(path: string) {
    selectedLoras = selectedLoras.filter((l) => l.path !== path);
  }

  function updateLoraMultiplier(path: string, multiplier: number) {
    selectedLoras = selectedLoras.map((l) =>
      l.path === path ? { ...l, multiplier } : l
    );
  }

  function getLoraName(path: string): string {
    return availableLoras.find((l) => l.path === path)?.name ?? path;
  }

  async function generate() {
    const trimmedPrompt = prompt.trim();
    if (!trimmedPrompt || !$selectedModelStore || isGenerating || savedJob) return;

    await iface.run(async (signal) => {
      if ($apiModeStore === "sdcpp") {
        if (reading) throw new Error("Wait for image uploads to finish.");
        const request = buildSdcppRequest($selectedModelStore, trimmedPrompt, settings, files, loras);
        const id = await createSdcppImage(request);
        $savedJobStore = id;
        await followImage(id, signal);
      } else if (isSdapi) {
        const [w, h] = $selectedSizeStore.split("x").map(Number);
        const request = {
          model: $selectedModelStore,
          prompt: trimmedPrompt,
          negative_prompt: $sdNegativePromptStore || undefined,
          width: w,
          height: h,
          steps: $sdStepsStore,
          cfg_scale: $sdCfgScaleStore,
          seed: $sdSeedStore,
          batch_size: $sdBatchSizeStore,
          sampler_name: $sdSamplerStore || undefined,
          scheduler: $sdSchedulerStore || undefined,
          lora: selectedLoras.length > 0 ? selectedLoras : undefined,
        };

        const response = await generateSdImage(request, signal);
        if (response.images && response.images.length > 0) {
          generatedImages = response.images.map(
            (img) => `data:image/png;base64,${img}`
          );
        }
      } else {
        const response = await generateImage(
          $selectedModelStore,
          trimmedPrompt,
          $selectedSizeStore,
          signal
        );

        if (response.data && response.data.length > 0) {
          const imageData = response.data[0];
          if (imageData.b64_json) {
            generatedImages = [`data:image/png;base64,${imageData.b64_json}`];
          } else if (imageData.url) {
            generatedImages = [imageData.url];
          }
        }
      }
    });
  }

  let statusText = $derived.by(() => {
    if (!isSdcpp && !savedJob) return "Generating image...";
    if (!job) return savedJob ? "Checking on the image..." : "Loading model...";
    if (job.status === "queued") return "Waiting for the server to start...";
    if (job.status === "completed") return "Downloading image...";
    if (!job.stage) return `Generating image... ${job.progress ?? 0}%`;
    return `Generating image, ${job.stage}...${job.progress === undefined ? "" : ` ${job.progress}%`}`;
  });

  async function discardImage(id: string) {
    await cancelSdcppJob(id);
    $savedJobStore = null;
  }

  async function followImage(id: string, signal: AbortSignal) {
    try {
      generatedImages = await waitForSdcppImages(id, (update) => job = update, signal);
      $savedJobStore = null;
    } catch (err) {
      if (signal.aborted) {
        await discardImage(id);
      } else if (err instanceof GenerationJobNotFoundError || (job && !["queued", "in_progress", "completed"].includes(job.status))) {
        $savedJobStore = null;
      }
      throw err;
    } finally {
      job = undefined;
    }
  }

  onMount(() => {
    const id = savedJob;
    if (!id) return;
    void iface.run(async (signal) => {
      try {
        await followImage(id, signal);
      } catch (err) {
        if (!(err instanceof GenerationJobNotFoundError)) throw err;
      }
    });
  });

  function checkAgain() {
    const id = savedJob;
    if (id) void iface.run((signal) => followImage(id, signal));
  }

  function discardUnfinished() {
    const id = savedJob;
    if (id) void iface.run(() => discardImage(id));
  }

  function clearImage() {
    generatedImages = [];
    $error = null;
    prompt = "";
  }

  function downloadImage(index: number = 0) {
    const img = generatedImages[index];
    if (!img) return;

    const link = document.createElement("a");
    link.href = img;
    link.download = `generated-image-${Date.now()}-${index}.${generatedImages[index].match(/^data:image\/(png|jpeg|webp)/)?.[1] ?? "png"}`;
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
  }

  function openFullscreen(index: number = 0) {
    fullscreenIndex = index;
    showFullscreen = true;
  }

  function closeFullscreen(event?: MouseEvent) {
    if (event && event.target !== event.currentTarget) {
      return;
    }
    showFullscreen = false;
  }

  function handleKeyDown(event: KeyboardEvent) {
    if (isSubmitEnter(event)) {
      event.preventDefault();
      generate();
    }
  }
</script>

<div class="flex h-full min-h-0 min-w-0 flex-col overflow-y-auto">
  <!-- Model selector and mode toggle -->
  <div class="shrink-0 flex flex-wrap gap-2 mb-4">
    <ModelSelector
      bind:value={$selectedModelStore}
      placeholder="Select an image model..."
      disabled={isGenerating}
      match={{ outputModalities: ["image"] }}
    />

    <Select.Root
      type="single"
      disabled={isGenerating}
      value={$apiModeStore}
      onValueChange={(v) => v && apiModeStore.set(v as ImageApiMode)}
    >
      <Select.Trigger class="h-9 w-32" aria-label="Image API">{$apiModeStore === "sdcpp" ? "SD.cpp" : isSdapi ? "SDAPI" : "OpenAI"}</Select.Trigger>
      <Select.Content>
        <Select.Item value="openai">OpenAI</Select.Item>
        <Select.Item value="sdcpp">SD.cpp</Select.Item>
        <Select.Item value="sdapi">SDAPI</Select.Item>
      </Select.Content>
    </Select.Root>

    <Select.Root
      type="single"
      value={!isSdcpp ? $selectedSizeStore : size === "Default size" ? "default" : size}
      onValueChange={(v) => v && setSize(v)}
    >
      <Select.Trigger class="h-9 w-40" aria-label="Image size">{isSdcpp ? size : $selectedSizeStore}</Select.Trigger>
      <Select.Content>
        {#if isSdcpp}
          <Select.Item value="default">Default size</Select.Item>
          <Select.Separator />
        {/if}
        <Select.Group>
          <Select.Label>Square</Select.Label>
          <Select.Item value="512x512">512x512</Select.Item>
          <Select.Item value="1024x1024">1024x1024</Select.Item>
        </Select.Group>
        <Select.Separator />
        <Select.Group>
          <Select.Label>Landscape</Select.Label>
          <Select.Item value="1024x768">1024x768 (4:3)</Select.Item>
          <Select.Item value="1280x720">1280x720 (16:9)</Select.Item>
          <Select.Item value="1792x1024">1792x1024 (SDXL)</Select.Item>
        </Select.Group>
        <Select.Separator />
        <Select.Group>
          <Select.Label>Portrait</Select.Label>
          <Select.Item value="768x1024">768x1024 (3:4)</Select.Item>
          <Select.Item value="720x1280">720x1280 (9:16)</Select.Item>
          <Select.Item value="1024x1792">1024x1792 (SDXL)</Select.Item>
        </Select.Group>
      </Select.Content>
    </Select.Root>

    {#if isSdcpp}
      <Button variant="outline" class="h-9" onclick={() => showNativeSettings = true} disabled={!$selectedModelStore}>
        Settings{changes > 0 ? ` (${changes})` : ""}
      </Button>
    {:else if isSdapi}
      <Button variant="outline" onclick={() => showSettings = true}>
        Settings
      </Button>
    {/if}
  </div>

  <NativeSettings image model={$selectedModelStore} bind:open={showNativeSettings}
    bind:settings={() => settings, saveSettings} bind:files bind:loras bind:reading />

  <!-- Keep settings from consuming the image preview's height. -->
  {#if isSdapi}
    <Dialog.Root bind:open={showSettings}>
    <Dialog.Content class="max-h-[85dvh] overflow-y-auto sm:max-w-2xl">
      <Dialog.Header>
        <Dialog.Title>Image Settings</Dialog.Title>
        <Dialog.Description>Configure SDAPI generation parameters and LoRAs.</Dialog.Description>
      </Dialog.Header>
      <div class="grid grid-cols-2 md:grid-cols-4 gap-3 mb-3">
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">Steps</span>
          <Input
            type="number"
            class="h-8"
            bind:value={$sdStepsStore}
            min="1"
            max="150"
          />
        </label>
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">CFG Scale</span>
          <Input
            type="number"
            class="h-8"
            bind:value={$sdCfgScaleStore}
            min="1"
            max="30"
            step="0.5"
          />
        </label>
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">Seed (-1 = random)</span>
          <Input
            type="number"
            class="h-8"
            bind:value={$sdSeedStore}
            min="-1"
          />
        </label>
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">Batch Size</span>
          <Input
            type="number"
            class="h-8"
            bind:value={$sdBatchSizeStore}
            min="1"
            max="8"
          />
        </label>
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">Sampler</span>
          <Select.Root
            type="single"
            value={$sdSamplerStore}
            onValueChange={(v) => sdSamplerStore.set(v ?? "")}
          >
            <Select.Trigger class="h-8">{$sdSamplerStore || "Default"}</Select.Trigger>
            <Select.Content>
              <Select.Item value="">Default</Select.Item>
              <Select.Item value="euler_a">euler_a</Select.Item>
              <Select.Item value="euler">euler</Select.Item>
              <Select.Item value="heun">heun</Select.Item>
              <Select.Item value="dpm2">dpm2</Select.Item>
              <Select.Item value="dpmpp2s_a">dpmpp2s_a</Select.Item>
              <Select.Item value="dpmpp2m">dpmpp2m</Select.Item>
              <Select.Item value="dpmpp2mv2">dpmpp2mv2</Select.Item>
              <Select.Item value="ipndm">ipndm</Select.Item>
              <Select.Item value="ipndm_v">ipndm_v</Select.Item>
              <Select.Item value="lcm">lcm</Select.Item>
              <Select.Item value="ddim_trailing">ddim_trailing</Select.Item>
              <Select.Item value="tcd">tcd</Select.Item>
            </Select.Content>
          </Select.Root>
        </label>
        <label class="flex flex-col gap-1">
          <span class="text-xs text-muted-foreground">Scheduler</span>
          <Select.Root
            type="single"
            value={$sdSchedulerStore}
            onValueChange={(v) => sdSchedulerStore.set(v ?? "")}
          >
            <Select.Trigger class="h-8">{$sdSchedulerStore || "Auto for model"}</Select.Trigger>
            <Select.Content>
              <Select.Item value="">Auto for model</Select.Item>
              <Select.Item value="discrete">discrete</Select.Item>
              <Select.Item value="karras">karras</Select.Item>
              <Select.Item value="exponential">exponential</Select.Item>
              <Select.Item value="ays">ays</Select.Item>
              <Select.Item value="gits">gits</Select.Item>
            </Select.Content>
          </Select.Root>
        </label>
      </div>

      <label class="flex flex-col gap-1 mb-3">
        <span class="text-xs text-muted-foreground">Negative Prompt</span>
        <Textarea
          bind:value={$sdNegativePromptStore}
          class="max-h-32 resize-none overflow-y-auto"
          rows={2}
          placeholder="Elements to avoid..."
        ></Textarea>
      </label>

      <!-- LoRA Selection -->
      <div>
        <span class="text-xs text-muted-foreground block mb-1">LoRAs</span>
        <div class="flex items-center gap-2 mb-2">
          <Button
            variant="outline"
            size="sm"
            onclick={loadLoras}
            disabled={!$selectedModelStore || isLoadingLoras}
          >
            {isLoadingLoras ? "Loading..." : lorasLoaded ? "Reload LoRAs" : "Load LoRAs"}
          </Button>
          {#if lorasLoaded && availableLoras.length > 0}
            <Select.Root
              type="single"
              value=""
              onValueChange={(v) => {
                if (v) {
                  const lora = availableLoras.find((l) => l.path === v);
                  if (lora && !selectedLoras.some((s) => s.path === v)) {
                    selectedLoras = [...selectedLoras, { path: lora.path, multiplier: 1.0 }];
                  }
                }
              }}
            >
              <Select.Trigger class="h-8 flex-1">Add a LoRA...</Select.Trigger>
              <Select.Content>
                {#each availableLoras.filter((l) => !selectedLoras.some((s) => s.path === l.path)) as lora (lora.path)}
                  <Select.Item value={lora.path}>{lora.name}</Select.Item>
                {/each}
              </Select.Content>
            </Select.Root>
          {/if}
        </div>
        {#if loraError}
          <p class="text-xs text-red-500 mb-1">{loraError}</p>
        {/if}
        {#if lorasLoaded && availableLoras.length === 0}
          <p class="text-xs text-muted-foreground">No LoRAs available</p>
        {/if}
        {#if selectedLoras.length > 0}
          <div class="flex flex-col gap-1.5">
            {#each selectedLoras as lora}
              <div class="flex items-center gap-2 text-sm">
                <span class="flex-1 truncate">{getLoraName(lora.path)}</span>
                <Input
                  type="number"
                  class="h-7 w-20 text-xs"
                  value={lora.multiplier}
                  oninput={(e) => updateLoraMultiplier(lora.path, parseFloat((e.target as HTMLInputElement).value) || 1)}
                  min="0"
                  max="2"
                  step="0.1"
                />
                <Button
                  variant="outline"
                  size="sm"
                  class="h-7 px-1.5 text-xs hover:bg-destructive hover:text-destructive-foreground"
                  onclick={() => removeLora(lora.path)}
                  aria-label="Remove LoRA"
                >
                  <X class="size-3" />
                </Button>
              </div>
            {/each}
          </div>
        {/if}
      </div>
      <Dialog.Footer>
        <Button onclick={() => showSettings = false}>Done</Button>
      </Dialog.Footer>
    </Dialog.Content>
    </Dialog.Root>
  {/if}

  <!-- Empty state for no models configured -->
  {#if !$hasListedModels}
    <EmptyState message="No models configured. Add models to your configuration to generate images." />
  {:else}
    <!-- Image display area -->
    <div class="min-h-48 min-w-0 flex-1 overflow-hidden mb-4 flex items-center justify-center bg-background border border-border rounded-md" role="region" aria-label="Generated images">
      {#if isGenerating}
        <div class="flex max-h-full w-full max-w-xs flex-col items-center px-4 text-center text-muted-foreground">
          {#if job?.preview}
            <img src={job.preview} alt="Generation preview" class="mb-2 min-h-0 w-full object-contain" />
          {:else}
            <div class="w-8 h-8 border-4 border-primary border-t-transparent rounded-full animate-spin mb-2"></div>
          {/if}
          <p role="status">{statusText}</p>
          {#if job?.status === "in_progress" && !(job.stage && job.progress === undefined)}
            <div
              class="bg-muted mt-3 h-1.5 w-full shrink-0 overflow-hidden rounded-full"
              role="progressbar"
              aria-label="Image progress"
              aria-valuemin="0"
              aria-valuemax="100"
              aria-valuenow={job.progress ?? 0}
            >
              <div class="bg-primary h-full transition-[width] duration-500" style:width="{job.progress ?? 0}%"></div>
            </div>
          {/if}
        </div>
      {:else if $error}
        <!-- Keyboard users need to focus this region to scroll long API errors. -->
        <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
        <div
          class="h-full w-full overflow-auto text-center text-red-500 p-4 [overflow-wrap:anywhere]"
          role="region"
          aria-label="Image generation error"
          tabindex="0"
        >
          <p class="font-medium">Error</p>
          <p class="text-sm mt-1">{$error}</p>
        </div>
      {:else if generatedImages.length > 1}
        <div class="grid grid-cols-2 auto-rows-[minmax(10rem,1fr)] gap-2 p-2 w-full h-full min-h-0 overflow-auto">
          {#each generatedImages as img, i}
            <div class="relative flex min-h-0 min-w-0 items-center justify-center">
              <button
                class="h-full w-full min-h-0 min-w-0 p-0 border-0 bg-transparent cursor-pointer"
                onclick={() => openFullscreen(i)}
                aria-label="View fullscreen"
              >
                <img
                  src={img}
                  alt="AI generated content {i + 1}"
                  class="h-full w-full object-scale-down hover:opacity-90 transition-opacity"
                />
              </button>
              <Button
                variant="secondary"
                size="icon"
                class="absolute bottom-2 right-2 h-8 w-8 bg-black/60 hover:bg-black/80 text-white"
                onclick={(e) => { e.stopPropagation(); downloadImage(i); }}
                aria-label="Download image"
              >
                <Download class="size-4" />
              </Button>
            </div>
          {/each}
        </div>
      {:else if generatedImages.length === 1}
        <div class="relative h-full w-full min-h-0 min-w-0 flex items-center justify-center p-2">
          <button
            class="h-full w-full min-h-0 min-w-0 p-0 border-0 bg-transparent cursor-pointer"
            onclick={() => openFullscreen(0)}
            aria-label="View fullscreen"
          >
            <img
              src={generatedImages[0]}
              alt="AI generated content"
              class="h-full w-full object-scale-down hover:opacity-90 transition-opacity"
            />
          </button>
          <Button
            variant="secondary"
            size="icon"
            class="absolute bottom-2 right-2 bg-black/60 hover:bg-black/80 text-white"
            onclick={(e) => { e.stopPropagation(); downloadImage(0); }}
            aria-label="Download image"
          >
            <Download class="size-5" />
          </Button>
        </div>
      {:else}
        <div class="text-center text-muted-foreground">
          <p>Enter a prompt below to generate an image</p>
        </div>
      {/if}
    </div>

    <!-- Prompt input area -->
    <div class="shrink-0 flex flex-col md:flex-row gap-2">
      <ExpandableTextarea
        bind:value={prompt}
        class="max-h-32 overflow-y-auto md:max-h-40"
        placeholder="Describe the image you want to generate..."
        rows={3}
        onkeydown={handleKeyDown}
        disabled={isGenerating || !$selectedModelStore}
      />
      <div class="flex flex-row md:flex-col gap-2">
        {#if isGenerating}
          <Button variant="destructive" class="flex-1 md:flex-none" onclick={iface.cancel}>Cancel</Button>
        {:else if savedJob}
          <Button class="flex-1 md:flex-none" onclick={checkAgain}>Check again</Button>
          <Button variant="outline" class="flex-1 md:flex-none" onclick={discardUnfinished}>Discard</Button>
        {:else}
          <Button
            class="flex-1 md:flex-none"
            onclick={generate}
            disabled={!prompt.trim() || !$selectedModelStore || ($apiModeStore === "sdcpp" && reading > 0)}
          >
            Generate
          </Button>
          <Button
            variant="outline"
            class="flex-1 md:flex-none"
            onclick={clearImage}
            disabled={generatedImages.length === 0 && !$error && !prompt.trim()}
          >
            Clear
          </Button>
        {/if}
      </div>
    </div>
  {/if}
</div>

<!-- Fullscreen dialog -->
{#if showFullscreen && generatedImages[fullscreenIndex]}
  <div
    class="fixed inset-0 bg-black/90 z-50 flex items-center justify-center p-4"
    onclick={(e) => closeFullscreen(e)}
    onkeydown={(e) => e.key === 'Escape' && closeFullscreen()}
    role="dialog"
    aria-modal="true"
    tabindex="-1"
  >
    <Button
      variant="secondary"
      size="icon"
      class="absolute top-4 right-4 bg-black/60 hover:bg-black/80 text-white"
      onclick={() => closeFullscreen()}
      aria-label="Close fullscreen"
    >
      <X class="size-6" />
    </Button>
    <img
      src={generatedImages[fullscreenIndex]}
      alt="AI generated content"
      class="max-w-full max-h-full object-contain pointer-events-none"
    />
  </div>
{/if}
