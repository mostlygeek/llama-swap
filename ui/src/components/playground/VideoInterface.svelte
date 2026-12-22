<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import { hasListedModels } from "../../stores/api";
  import { persistentStore } from "../../stores/persistent";
  import { createPlaygroundInterface } from "../../lib/playgroundInterface";
  import { createVideo, deleteVideo, downloadVideo, VideoNotFoundError, waitForVideo } from "../../lib/videoApi";
  import { playgroundStores } from "../../stores/playgroundActivity";
  import { isSubmitEnter } from "../../lib/ime";
  import type { VideoJob } from "../../lib/types";
  import ModelSelector from "./ModelSelector.svelte";
  import ExpandableTextarea from "./ExpandableTextarea.svelte";
  import EmptyState from "../EmptyState.svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Input } from "$lib/components/ui/input/index.js";
  import * as Select from "$lib/components/ui/select/index.js";
  import { Download } from "@lucide/svelte";

  const sizes = [
    { label: "Landscape", values: ["480x320", "832x480", "1280x720"] },
    { label: "Portrait", values: ["320x480", "480x832", "720x1280"] },
  ];

  const iface = createPlaygroundInterface("playground-video-model", playgroundStores.videoGenerating);
  const selectedModelStore = iface.selectedModel;
  const busyStore = iface.busy;
  const error = iface.error;
  const sizeStore = persistentStore<string>("playground-video-size", "832x480");
  const secondsStore = persistentStore<number>("playground-video-seconds", 4);
  // Kept so that a page reload picks up the job, which can take many minutes.
  const jobIdStore = persistentStore<string | null>("playground-video-job", null);

  let prompt = $state("");
  let isGenerating = $derived($busyStore);
  let job = $state<VideoJob | null>(null);
  let videoUrl = $state<string | null>(null);
  // A job that may still be running after its status or download failed.
  let hasUnfinishedJob = $derived(!isGenerating && !videoUrl && $jobIdStore !== null);

  let statusText = $derived.by(() => {
    if (!job) return $jobIdStore ? "Checking on the video..." : "Loading model...";
    if (job.status === "queued") return "Waiting for the server to start...";
    if (job.status === "completed") return "Downloading video...";
    return `Generating video... ${job.progress ?? 0}%`;
  });

  function setVideo(blob: Blob | null) {
    if (videoUrl) URL.revokeObjectURL(videoUrl);
    videoUrl = blob && URL.createObjectURL(blob);
  }

  /** Keeps the job ID when deleting fails, so that it can be tried again. */
  async function discard(id: string) {
    await deleteVideo(id).catch((err) => {
      if (!(err instanceof VideoNotFoundError)) throw err;
    });
    $jobIdStore = null;
  }

  async function follow(id: string, signal: AbortSignal) {
    try {
      await waitForVideo(id, (update) => (job = update), signal);
      setVideo(await downloadVideo(id, signal));
    } catch (err) {
      if (signal.aborted) {
        await discard(id);
      } else if (err instanceof VideoNotFoundError || (job && !["queued", "in_progress", "completed"].includes(job.status))) {
        $jobIdStore = null;
      }
      throw err;
    }
  }

  async function generate() {
    const trimmedPrompt = prompt.trim();
    if (!trimmedPrompt || !$selectedModelStore || isGenerating || hasUnfinishedJob) return;

    setVideo(null);
    job = null;
    $jobIdStore = null;
    await iface.run(async (signal) => {
      const created = await createVideo(
        {
          model: $selectedModelStore,
          prompt: trimmedPrompt,
          size: $sizeStore,
          seconds: $secondsStore > 0 ? String($secondsStore) : undefined,
        },
        signal
      );
      job = created;
      $jobIdStore = created.id;
      await follow(created.id, signal);
    });
  }

  onMount(() => {
    const id = $jobIdStore;
    if (!id) return;
    void iface.run(async (signal) => {
      try {
        await follow(id, signal);
      } catch (err) {
        // A video from an earlier visit that is gone is not worth an error.
        if (!(err instanceof VideoNotFoundError)) throw err;
      }
    });
  });

  onDestroy(() => setVideo(null));

  function checkAgain() {
    const id = $jobIdStore;
    if (id) void iface.run((signal) => follow(id, signal));
  }

  function discardUnfinished() {
    const id = $jobIdStore;
    if (id) void iface.run(() => discard(id));
  }

  function clear() {
    setVideo(null);
    job = null;
    $jobIdStore = null;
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

    <Select.Root type="single" value={$sizeStore} onValueChange={(v) => v && sizeStore.set(v)}>
      <Select.Trigger class="h-9 w-32" aria-label="Video size">{$sizeStore}</Select.Trigger>
      <Select.Content>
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

    <label class="flex items-center gap-2 text-sm text-muted-foreground">
      <Input type="number" class="h-8 w-20" bind:value={$secondsStore} min="1" step="1" />
      seconds
    </label>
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
        <div class="w-full max-w-xs px-4 text-center text-muted-foreground">
          <div class="inline-block w-8 h-8 border-4 border-primary border-t-transparent rounded-full animate-spin mb-2"></div>
          <p role="status">{statusText}</p>
          {#if job?.status === "in_progress"}
            <div
              class="bg-muted mt-3 h-1.5 overflow-hidden rounded-full"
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
          <!-- Generated clips have no captions to offer. -->
          <!-- svelte-ignore a11y_media_has_caption -->
          <video src={videoUrl} class="h-full w-full object-contain" controls loop playsinline></video>
          <Button
            variant="secondary"
            size="icon"
            class="absolute top-2 right-2 bg-black/60 hover:bg-black/80 text-white"
            href={videoUrl}
            download="{job?.id ?? 'generated-video'}.mp4"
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
            disabled={!prompt.trim() || !$selectedModelStore}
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
