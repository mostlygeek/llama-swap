<script lang="ts">
  import type { EmbeddingScene } from "../../lib/embeddingStage";
  import type { EmbeddingArtwork } from "../../lib/embeddingThemes";

  let { artwork, comparison = false, picture, load, helpId, label, placeholder }: {
    artwork?: () => Promise<EmbeddingArtwork>;
    comparison?: boolean;
    picture: string;
    load: () => Promise<{ createScene: (canvas: HTMLCanvasElement, still: boolean) => EmbeddingScene }>;
    helpId: string;
    label?: string;
    placeholder: string;
  } = $props();

  let canvas = $state<HTMLCanvasElement | null>(null);
  let scene = $state.raw<EmbeddingScene | null>(null);
  let failure = $state<string | null>(null);
  let ready = $state(false);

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
    ready = false;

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
    if (!scene || !artwork) return;
    const target = scene;
    const compare = comparison;
    let cancelled = false;
    failure = null;

    artwork()
      .then(({ vector, comparison, themes }) => {
        if (cancelled) return;
        const values = compare ? comparison : vector;
        if (!values) throw new Error("The comparison embedding was missing");
        target.show(values, themes);
        ready = true;
      })
      .catch((e) => !cancelled && fail(e));

    return () => {
      cancelled = true;
    };
  });
</script>

<div class="relative overflow-hidden rounded-lg bg-[radial-gradient(circle_at_50%_40%,#3a3350,#15131f_60%,#0a0a12)]">
  {#if artwork}
    <!-- Changing the style creates a new WebGL context. -->
    {#key picture}
      <!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions (The canvas is a keyboard-operated widget.) -->
      <div
        class="absolute inset-0 outline-none focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-white/70"
        class:invisible={failure}
        role="application"
        tabindex={ready && !failure ? 0 : -1}
        aria-label={label ? `${label}, rotatable 3D ${picture}` : `Rotatable 3D ${picture} generated from the embedding`}
        aria-describedby={helpId}
        onkeydown={(event) => scene?.handleKeyDown(event)}
      >
        <canvas bind:this={canvas} class="size-full cursor-grab active:cursor-grabbing" aria-hidden="true"></canvas>
      </div>
    {/key}
    {#if failure}
      <p class="absolute inset-0 flex items-center justify-center p-4 text-center text-sm text-white/70">
        The {picture} could not be drawn: {failure}. It needs WebGL 2 and a model that can embed multiple texts.
      </p>
    {:else if !ready}
      <p class="pointer-events-none absolute inset-0 flex items-center justify-center p-4 text-center text-sm text-white/70" role="status">
        Preparing visualization…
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
