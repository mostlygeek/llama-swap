<script lang="ts">
  import type { EmbeddingScene } from "../../lib/embeddingStage";
  import { themeEmbeddings } from "../../lib/embeddingThemes";

  let { model, vector, picture, load, label, placeholder }: {
    model: string;
    vector?: number[];
    picture: string;
    load: () => Promise<{ createScene: (canvas: HTMLCanvasElement, still: boolean) => EmbeddingScene }>;
    label?: string;
    placeholder: string;
  } = $props();

  let canvas = $state<HTMLCanvasElement | null>(null);
  let scene = $state.raw<EmbeddingScene | null>(null);
  let failure = $state<string | null>(null);

  function fail(e: unknown) {
    console.error("Could not draw the embedding", e);
    failure = e instanceof Error ? e.message : String(e);
  }

  // Keep the scene alive across vector updates so it can morph in place.
  $effect(() => {
    if (!canvas) return;
    const target = canvas;
    const still = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    let created: EmbeddingScene | null = null;
    let cancelled = false;
    failure = null;

    load()
      .then(({ createScene }) => {
        if (!cancelled) scene = created = createScene(target, still);
      })
      .catch((e) => !cancelled && fail(e));

    return () => {
      cancelled = true;
      scene = null;
      created?.dispose();
    };
  });

  $effect(() => {
    if (!scene || !vector) return;
    const target = scene;
    const values = vector;
    let cancelled = false;
    failure = null;

    themeEmbeddings(model)
      .then((themes) => {
        if (!cancelled) target.show(values, themes);
      })
      .catch((e) => !cancelled && fail(e));

    return () => {
      cancelled = true;
    };
  });
</script>

<div class="relative overflow-hidden rounded-lg bg-[radial-gradient(circle_at_50%_40%,#3a3350,#15131f_60%,#0a0a12)]">
  {#if vector}
    <!-- Changing the style creates a new WebGL context. -->
    {#key picture}
      <canvas
        bind:this={canvas}
        class="absolute inset-0 size-full cursor-grab active:cursor-grabbing"
        class:invisible={failure}
        aria-label={label ? `${label}, rotatable 3D ${picture}` : `Rotatable 3D ${picture} generated from the embedding`}
      ></canvas>
    {/key}
    {#if failure}
      <p class="absolute inset-0 flex items-center justify-center p-4 text-center text-sm text-white/70">
        The {picture} could not be drawn: {failure}. It needs WebGL 2 and one extra request to the embedding model.
      </p>
    {/if}
  {:else}
    <p class="absolute inset-0 flex items-center justify-center p-4 text-center text-sm text-white/70">
      {placeholder}
    </p>
  {/if}
  {#if label}
    <span class="pointer-events-none absolute bottom-2 left-2 rounded bg-black/50 px-2 py-1 text-xs text-white">
      {label}
    </span>
  {/if}
</div>
