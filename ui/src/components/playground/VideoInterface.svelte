<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import { hasListedModels } from "../../stores/api";
  import { persistentStore } from "../../stores/persistent";
  import { createPlaygroundInterface } from "../../lib/playgroundInterface";
  import {
    createVideo,
    deleteVideo,
    downloadVideo,
    VideoNotFoundError,
    waitForVideo,
    withDeleteTimeout,
  } from "../../lib/videoApi";
  import {
    buildSdcppRequest,
    cancelSdcppVideo,
    createSdcppVideo,
    waitForSdcppVideo,
    type SdcppFile,
    type SdcppLora,
    type SdcppSettings,
  } from "../../lib/sdcppVideo";
  import { playgroundStores } from "../../stores/playgroundActivity";
  import { isSubmitEnter } from "../../lib/ime";
  import type { VideoApiMode, VideoJob } from "../../lib/types";
  import ModelSelector from "./ModelSelector.svelte";
  import ExpandableTextarea from "./ExpandableTextarea.svelte";
  import SdcppVideoSettings from "./SdcppVideoSettings.svelte";
  import EmptyState from "../EmptyState.svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import * as Select from "$lib/components/ui/select/index.js";
  import { Download } from "@lucide/svelte";

  const sizes = [
    { label: "Landscape", values: ["480x320", "832x480", "1280x720"] },
    { label: "Portrait", values: ["320x480", "480x832", "720x1280"] },
  ];

  interface SavedJob {
    api: VideoApiMode;
    id: string;
  }

  const apiNames: Record<VideoApiMode, string> = { openai: "OpenAI", sdcpp: "SD.cpp" };
  const extensions: Record<string, string> = {
    "video/mp4": "mp4",
    "video/webm": "webm",
    "video/x-msvideo": "avi",
    "image/webp": "webp",
  };

  const iface = createPlaygroundInterface("playground-video-model", playgroundStores.videoGenerating);
  const selectedModelStore = iface.selectedModel;
  const busyStore = iface.busy;
  const error = iface.error;
  const sizeStore = persistentStore<string>("playground-video-size", "832x480");
  const secondsStore = persistentStore<number>("playground-video-seconds", 4);
  // Kept so that a page reload picks up the job, which can take many minutes.
  // The API is the one it was created with, whatever is selected now.
  const savedJobStore = persistentStore<SavedJob | string | null>("playground-video-job", null);
  // Before there was a second API only the ID was saved.
  let savedJob = $derived(
    typeof $savedJobStore === "string" ? { api: "openai" as const, id: $savedJobStore } : $savedJobStore
  );
  const apiModeStore = persistentStore<VideoApiMode>("playground-video-api-mode", "openai");
  /** Settings by model, because useful values differ a lot between models. */
  const sdcppSettingsStore = persistentStore<Record<string, SdcppSettings>>("playground-video-sdcpp", {});

  let prompt = $state("");
  let isGenerating = $derived($busyStore);
  let job = $state<VideoJob | null>(null);
  let videoUrl = $state<string | null>(null);
  let videoType = $state("");
  let showSettings = $state(false);
  let sdcppFiles = $state.raw<Record<string, SdcppFile[]>>({});
  let sdcppLoras = $state.raw<SdcppLora[]>([]);
  let sdcppReading = $state(0);
  // A job that may still be running after its status or download failed.
  let hasUnfinishedJob = $derived(!isGenerating && !videoUrl && savedJob !== null);

  let isSdcpp = $derived($apiModeStore === "sdcpp");
  let isReadingFiles = $derived(isSdcpp && sdcppReading > 0);
  let sdcppSettings = $derived($sdcppSettingsStore[$selectedModelStore] ?? {});
  let sdcppSize = $derived(
    sdcppSettings.width || sdcppSettings.height
      ? `${sdcppSettings.width ?? "auto"}x${sdcppSettings.height ?? "auto"}`
      : "Default size"
  );
  let sdcppChanges = $derived(
    Object.keys(sdcppSettings).length + Object.values(sdcppFiles).flat().length + sdcppLoras.length
  );

  // A LoRA is a path on the server of one model.
  $effect(() => {
    void $selectedModelStore;
    sdcppLoras = [];
  });

  function setSdcppSettings(settings: SdcppSettings) {
    $sdcppSettingsStore = { ...$sdcppSettingsStore, [$selectedModelStore]: settings };
  }

  function setSize(size: string) {
    if (!isSdcpp) {
      $sizeStore = size;
      return;
    }
    const { width: _width, height: _height, ...rest } = sdcppSettings;
    const [width, height] = size.split("x").map(Number);
    setSdcppSettings(size === "default" ? rest : { ...rest, width, height });
  }

  function setFrames(frames: number | null | undefined) {
    const { video_frames: _, ...rest } = sdcppSettings;
    setSdcppSettings(frames ? { ...rest, video_frames: frames } : rest);
  }

  let statusText = $derived.by(() => {
    if (!job) return savedJob ? "Checking on the video..." : "Loading model...";
    if (job.status === "queued") return "Waiting for the server to start...";
    if (job.status === "completed") return "Downloading video...";
    if (!job.stage) return `Generating video... ${job.progress ?? 0}%`;
    return `Generating video, ${job.stage}...${job.progress === undefined ? "" : ` ${job.progress}%`}`;
  });

  function setVideo(blob: Blob | null) {
    if (videoUrl) URL.revokeObjectURL(videoUrl);
    videoUrl = blob && URL.createObjectURL(blob);
    videoType = blob?.type ?? "";
  }

  /** Keeps the job ID when deleting fails, so that it can be tried again. */
  async function discard({ api, id }: SavedJob) {
    const remove = api === "sdcpp"
      ? withDeleteTimeout((signal) => cancelSdcppVideo(id, signal))
      : deleteVideo(id);
    await remove.catch((err) => {
      if (!(err instanceof VideoNotFoundError)) throw err;
    });
    $savedJobStore = null;
  }

  async function follow(saved: SavedJob, signal: AbortSignal) {
    const { api, id } = saved;
    try {
      if (api === "sdcpp") {
        setVideo(await waitForSdcppVideo(id, (update) => (job = update), signal));
      } else {
        await waitForVideo(id, (update) => (job = update), signal);
        setVideo(await downloadVideo(id, signal));
      }
    } catch (err) {
      if (signal.aborted) {
        await discard(saved);
      } else if (err instanceof VideoNotFoundError || (job && !["queued", "in_progress", "completed"].includes(job.status))) {
        $savedJobStore = null;
      }
      throw err;
    }
  }

  async function generate() {
    const trimmedPrompt = prompt.trim();
    if (!trimmedPrompt || !$selectedModelStore || isGenerating || hasUnfinishedJob || isReadingFiles) return;

    setVideo(null);
    job = null;
    $savedJobStore = null;
    await iface.run(async (signal) => {
      const api = $apiModeStore;
      const created = api === "sdcpp"
        ? await createSdcppVideo(
            buildSdcppRequest($selectedModelStore, trimmedPrompt, sdcppSettings, sdcppFiles, sdcppLoras),
            signal
          )
        : await createVideo(
            {
              model: $selectedModelStore,
              prompt: trimmedPrompt,
              size: $sizeStore,
              seconds: $secondsStore > 0 ? String($secondsStore) : undefined,
            },
            signal
          );
      job = created;
      const saved = { api, id: created.id };
      $savedJobStore = saved;
      await follow(saved, signal);
    });
  }

  onMount(() => {
    const saved = savedJob;
    if (!saved) return;
    void iface.run(async (signal) => {
      try {
        await follow(saved, signal);
      } catch (err) {
        // A video from an earlier visit that is gone is not worth an error.
        if (!(err instanceof VideoNotFoundError)) throw err;
      }
    });
  });

  onDestroy(() => setVideo(null));

  function checkAgain() {
    const saved = savedJob;
    if (saved) void iface.run((signal) => follow(saved, signal));
  }

  function discardUnfinished() {
    const saved = savedJob;
    if (saved) void iface.run(() => discard(saved));
  }

  function clear() {
    setVideo(null);
    job = null;
    $savedJobStore = null;
    $error = null;
    prompt = "";
  }

  function handleKeyDown(event: KeyboardEvent) {
    if (isSubmitEnter(event)) {
      event.preventDefault();
      generate();
    }
  }
</script>

<div class="flex h-full min-h-0 min-w-0 flex-col overflow-y-auto">
  <div class="shrink-0 flex flex-wrap gap-2 mb-4">
    <ModelSelector
      bind:value={$selectedModelStore}
      placeholder="Select a video model..."
      disabled={isGenerating}
      match={{ outputModalities: ["video"] }}
    />

    <Select.Root
      type="single"
      value={$apiModeStore}
      onValueChange={(v) => v && apiModeStore.set(v as VideoApiMode)}
      disabled={isGenerating}
    >
      <Select.Trigger class="h-9 w-28" aria-label="Video API">{apiNames[$apiModeStore]}</Select.Trigger>
      <Select.Content>
        {#each Object.entries(apiNames) as [value, name] (value)}
          <Select.Item {value}>{name}</Select.Item>
        {/each}
      </Select.Content>
    </Select.Root>

    <Select.Root
      type="single"
      value={!isSdcpp ? $sizeStore : sdcppSize === "Default size" ? "default" : sdcppSize}
      onValueChange={(v) => v && setSize(v)}
    >
      <Select.Trigger class="h-9 w-32" aria-label="Video size">{isSdcpp ? sdcppSize : $sizeStore}</Select.Trigger>
      <Select.Content>
        {#if isSdcpp}
          <Select.Item value="default">Default size</Select.Item>
          <Select.Separator />
        {/if}
        {#each sizes as group, i (group.label)}
          {#if i > 0}<Select.Separator />{/if}
          <Select.Group>
            <Select.Label>{group.label}</Select.Label>
            {#each group.values as size (size)}
              <Select.Item value={size}>{size}</Select.Item>
            {/each}
          </Select.Group>
        {/each}
      </Select.Content>
    </Select.Root>

    {#if isSdcpp}
      <label class="flex items-center gap-2 text-sm text-muted-foreground">
        <Input
          type="number"
          class="h-8 w-24"
          min="1"
          step="1"
          placeholder="Default"
          bind:value={() => sdcppSettings.video_frames ?? null, (v) => setFrames(v as number | null)}
        />
        frames
      </label>
      <Button variant="outline" class="h-9" onclick={() => (showSettings = true)} disabled={!$selectedModelStore}>
        Settings{sdcppChanges > 0 ? ` (${sdcppChanges})` : ""}
      </Button>
    {:else}
      <label class="flex items-center gap-2 text-sm text-muted-foreground">
        <Input type="number" class="h-8 w-20" bind:value={$secondsStore} min="1" step="1" />
        seconds
      </label>
    {/if}
    <!-- Stays when the API changes, because it may still be reading files. -->
    <SdcppVideoSettings
      bind:open={showSettings}
      model={$selectedModelStore}
      bind:settings={() => sdcppSettings, setSdcppSettings}
      bind:files={sdcppFiles}
      bind:loras={sdcppLoras}
      bind:reading={sdcppReading}
    />
  </div>

  {#if !$hasListedModels}
    <EmptyState message="No models configured. Add models to your configuration to generate videos." />
  {:else}
    <div
      class="min-h-48 min-w-0 flex-1 overflow-hidden mb-4 flex items-center justify-center bg-background border border-border rounded-md"
      role="region"
      aria-label="Generated video"
    >
      {#if isGenerating}
        <div class="flex max-h-full w-full max-w-xs flex-col items-center px-4 text-center text-muted-foreground">
          {#if job?.preview}
            <img src={job.preview} alt="Preview of the unfinished video" class="mb-2 min-h-0 w-full object-contain" />
          {:else}
            <div class="w-8 h-8 border-4 border-primary border-t-transparent rounded-full animate-spin mb-2"></div>
          {/if}
          <p role="status">{statusText}</p>
          {#if job?.status === "in_progress" && !(job.stage && job.progress === undefined)}
            <div
              class="bg-muted mt-3 h-1.5 w-full shrink-0 overflow-hidden rounded-full"
              role="progressbar"
              aria-label="Video progress"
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
          aria-label="Video generation error"
          tabindex="0"
        >
          <p class="font-medium">Error</p>
          <p class="text-sm mt-1">{$error}</p>
        </div>
      {:else if videoUrl}
        <div class="relative h-full w-full min-h-0 min-w-0 flex items-center justify-center p-2">
          {#if videoType.startsWith("image/")}
            <img src={videoUrl} alt="Generated clip" class="h-full w-full object-contain" />
          {:else if videoType === "video/x-msvideo"}
            <p class="text-muted-foreground">The video is ready. Browsers cannot play AVI, so download it to watch it.</p>
          {:else}
            <!-- Generated clips have no captions to offer. -->
            <!-- svelte-ignore a11y_media_has_caption -->
            <video src={videoUrl} class="h-full w-full object-contain" controls loop playsinline></video>
          {/if}
          <Button
            variant="secondary"
            size="icon"
            class="absolute top-2 right-2 bg-black/60 hover:bg-black/80 text-white"
            href={videoUrl}
            download="{job?.id ?? 'generated-video'}.{extensions[videoType] ?? 'mp4'}"
            aria-label="Download video"
          >
            <Download class="size-5" />
          </Button>
        </div>
      {:else}
        <p class="text-center text-muted-foreground">Enter a prompt below to generate a video</p>
      {/if}
    </div>

    <div class="shrink-0 flex flex-col md:flex-row gap-2">
      <ExpandableTextarea
        bind:value={prompt}
        class="max-h-32 overflow-y-auto md:max-h-40"
        placeholder="Describe the video you want to generate..."
        rows={3}
        onkeydown={handleKeyDown}
        disabled={isGenerating || !$selectedModelStore}
      />
      <div class="flex flex-row md:flex-col gap-2">
        {#if isGenerating}
          <Button variant="destructive" class="flex-1 md:flex-none" onclick={iface.cancel}>Cancel</Button>
        {:else if hasUnfinishedJob}
          <Button class="flex-1 md:flex-none" onclick={checkAgain}>Check again</Button>
          <Button variant="outline" class="flex-1 md:flex-none" onclick={discardUnfinished}>Discard</Button>
        {:else}
          <Button
            class="flex-1 md:flex-none"
            onclick={generate}
            disabled={!prompt.trim() || !$selectedModelStore || isReadingFiles}
          >
            Generate
          </Button>
          <Button
            variant="outline"
            class="flex-1 md:flex-none"
            onclick={clear}
            disabled={!videoUrl && !$error && !prompt.trim()}
          >
            Clear
          </Button>
        {/if}
      </div>
    </div>
  {/if}
</div>
