<script lang="ts">
  import { onMount } from "svelte";
  import { Check, Copy, LoaderCircle } from "@lucide/svelte";
  import { activeProfile, hasListedModels, playgroundModels, profiles } from "../../stores/api";
  import { createPlaygroundInterface } from "../../lib/playgroundInterface";
  import { embeddings } from "../../lib/embeddingsApi";
  import { embedRoutedArtwork, themeEmbeddings, type EmbeddingArtwork } from "../../lib/embeddingThemes";
  import { randomQuote } from "../../lib/embeddingQuotes";
  import { copyText } from "../../lib/clipboard";
  import { isComposingKey } from "../../lib/ime";
  import { matchesModel, type ModelMatcher } from "../../lib/modelUtils";
  import { formatEmbeddingValue } from "../../lib/embeddingMatrix";
  import { loginRequired } from "../../lib/uiAuth";
  import { persistentStore } from "../../stores/persistent";
  import { selectedPlaygroundTab } from "../../stores/playground";
  import { playgroundStores } from "../../stores/playgroundActivity";
  import { currentRoute } from "../../stores/route";
  import EmbeddingArt from "./EmbeddingArt.svelte";
  import EmbeddingMatrix from "./EmbeddingMatrix.svelte";
  import ModelSelector from "./ModelSelector.svelte";
  import EmptyState from "../EmptyState.svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Label } from "$lib/components/ui/label/index.js";
  import { Switch } from "$lib/components/ui/switch/index.js";
  import { Tabs, TabsContent, TabsList, TabsTrigger } from "$lib/components/ui/tabs/index.js";
  import { Textarea } from "$lib/components/ui/textarea/index.js";

  const iface = createPlaygroundInterface("playground-embeddings-model", playgroundStores.embeddingsLoading);
  const selectedModelStore = iface.selectedModel;
  const loadingStore = iface.busy;
  const error = iface.error;

  const defaultInput = "Gravity bends light around stars";
  const matcher: ModelMatcher = { capabilities: ["embeddings"] };
  const PROGRESS_DELAY_MS = 300;
  const AUTO_DEBOUNCE_MS = 400;
  const viewStore = persistentStore("playground-embeddings-view", "art");
  const splitStore = persistentStore("playground-embeddings-split", false);

  let auto = $state(false);
  let input = $state(defaultInput);
  let comparisonDraft = $state("");
  let isLoading = $derived($loadingStore);
  let showProgress = $state(false);
  let split = $derived($viewStore === "art" && $splitStore);
  let comparisonInput = $derived(split && comparisonDraft.trim() ? comparisonDraft : "");
  let profilePin = $derived($profiles.find(({ id }) => id === $activeProfile)?.pins[$selectedModelStore]);
  let requestKey = $derived(JSON.stringify([$selectedModelStore, profilePin, input, comparisonInput]));
  let lastRequestKey = $state<string>();
  interface EmbeddingResult {
    vector: number[];
    comparison?: number[];
    usage?: { prompt_tokens: number; total_tokens: number };
    artwork: () => Promise<EmbeddingArtwork>;
  }
  let result = $state.raw<EmbeddingResult | null>(null);
  let copied = $state(false);
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  let hasInput = $derived($hasListedModels && Boolean($selectedModelStore) && input.trim() !== "");

  onMount(() => {
    try {
      localStorage.removeItem("playground-embeddings-input");
      localStorage.removeItem("playground-embeddings-comparison");
      localStorage.removeItem("playground-embeddings-auto");
    } catch {
      // The playground also works when browser storage is unavailable.
    }
  });

  $effect(() => {
    if (!$loginRequired) return;
    iface.cancel();
    auto = false;
    resetDrafts();
  });

  $effect(() => {
    if (!isLoading) return;
    const timer = setTimeout(() => {
      showProgress = true;
    }, PROGRESS_DELAY_MS);
    return () => {
      clearTimeout(timer);
      showProgress = false;
    };
  });

  // Start with an embedding model selected, so Embed works on a first visit.
  $effect(() => {
    if ($selectedModelStore) return;
    const matching = $playgroundModels.filter((model) => !model.unlisted && matchesModel(model, matcher));
    const model =
      matching.find((model) => model.playgroundType === "model") ??
      matching.find((model) => model.playgroundType === "peer");
    if (model) $selectedModelStore = model.id;
  });

  $effect(() => {
    if (!auto || $loginRequired || $currentRoute !== "/playground" || $selectedPlaygroundTab !== "embeddings") return;
    if (!input.trim()) {
      result = null;
      $error = null;
    }
    if (requestKey === lastRequestKey) return;
    if (isLoading) {
      lastRequestKey = undefined;
      iface.cancel();
      return;
    }
    if (!hasInput) return;

    const timer = setTimeout(submit, AUTO_DEBOUNCE_MS);
    return () => clearTimeout(timer);
  });

  async function copyVector() {
    if (!result) return;
    if (!(await copyText(JSON.stringify(result.vector)))) return;
    copied = true;
    if (copyTimer !== null) clearTimeout(copyTimer);
    copyTimer = setTimeout(() => {
      copied = false;
    }, 1500);
  }

  $effect(() => () => {
    if (copyTimer !== null) clearTimeout(copyTimer);
  });

  async function submit() {
    if (!hasInput || isLoading || $loginRequired) return;

    const model = $selectedModelStore;
    const text = input;
    const comparison = comparisonInput;
    const routed = $profiles.some(({ pins }) => Object.hasOwn(pins, model)) ||
      $playgroundModels.some(({ id, playgroundType }) =>
        id === model && (playgroundType === "profile" || playgroundType === "selector")
      );
    const pairArtwork = routed && $viewStore === "art";
    lastRequestKey = requestKey;
    copied = false;

    await iface.run(async (signal) => {
      let artworkError: Error | undefined;
      try {
        if (pairArtwork) {
          try {
            const artwork = await embedRoutedArtwork(model, text, comparison, signal);
            if (!signal.aborted) result = { ...artwork, artwork: () => Promise.resolve(artwork) };
            return;
          } catch (e) {
            if (signal.aborted || $loginRequired) return;
            artworkError = e instanceof Error ? e : new Error(String(e));
          }
        }

        const response = await embeddings(model, comparison ? [text, comparison] : text, signal);
        if (signal.aborted) return;

        const data = response.data;
        if (!data?.length) throw new Error("The response contained no embeddings");
        const vector = (comparison ? data.find(({ index }) => index === 0) : data[0])?.embedding;
        const otherVector = comparison ? data.find(({ index }) => index === 1)?.embedding : undefined;
        if (!Array.isArray(vector) || (comparison && !Array.isArray(otherVector))) {
          throw new Error("The response contained an invalid embedding vector");
        }

        let pairedArtwork: Promise<EmbeddingArtwork> | undefined;
        const next: EmbeddingResult = {
          vector,
          comparison: otherVector,
          usage: response.usage,
          artwork: async () => {
            if (artworkError) throw artworkError;
            if (!routed) {
              const themes = await themeEmbeddings(model, response.model);
              return { vector, comparison: otherVector, themes };
            }

            // A result first viewed as numbers still needs a fresh, paired batch for art.
            return pairedArtwork ??= embedRoutedArtwork(model, text, comparison, new AbortController().signal)
              .then((artwork) => {
                if (result === next) result = { ...artwork, artwork: next.artwork };
                return artwork;
              })
              .catch((error) => {
                pairedArtwork = undefined;
                throw error;
              });
          },
        };
        result = next;
      } catch (e) {
        if (signal.aborted) return;
        result = null;
        throw e;
      }
    });
  }

  function embedRandom() {
    if (isLoading) return;
    input = randomQuote(input);
    submit();
  }

  function cancel() {
    lastRequestKey = requestKey;
    iface.cancel();
  }

  function clear() {
    if (isLoading) return;
    resetDrafts();
  }

  function resetDrafts() {
    input = defaultInput;
    comparisonDraft = "";
    lastRequestKey = requestKey;
    result = null;
    copied = false;
    $error = null;
  }

  function handleKeyDown(e: KeyboardEvent) {
    if (e.key === "Enter" && e.shiftKey && !isComposingKey(e)) {
      e.preventDefault();
      submit();
    }
  }

  let isCleared = $derived(input === defaultInput && !comparisonDraft && !result && !$error);
</script>

{#snippet emptyResult()}
  <div class="text-muted-foreground flex min-h-72 flex-1 items-center justify-center text-sm">
    {showProgress ? "Waiting for the embedding…" : "Embed some text to see its vector."}
  </div>
{/snippet}

<!-- Results stretch to fill the space left over. The tab itself only scrolls
     when the window is too short for their minimum height. -->
<div class="@container h-full overflow-y-auto">
  <div class="flex min-h-full flex-col gap-4 p-0.5 @3xl:flex-row @3xl:gap-6">
    <div class="flex shrink-0 flex-col gap-3 @3xl:sticky @3xl:top-0.5 @3xl:w-72 @3xl:self-start @5xl:w-80">
      <div class="flex">
        <ModelSelector
          bind:value={$selectedModelStore}
          placeholder="Select an embedding model..."
          disabled={showProgress}
          match={matcher}
        />
      </div>

      {#if $hasListedModels}
        <div class="flex flex-wrap items-center gap-x-5 gap-y-2">
          <div class="flex items-center gap-2">
            <Switch id="embeddings-auto" bind:checked={auto} />
            <Label for="embeddings-auto">Auto</Label>
          </div>
          {#if $viewStore === "art"}
            <div class="flex items-center gap-2">
              <Switch id="embeddings-split" bind:checked={$splitStore} />
              <Label for="embeddings-split">Split view</Label>
            </div>
          {/if}
        </div>

        <div class="flex flex-col gap-2">
          {#if split}
            <Label for="embeddings-input">Embedding A</Label>
          {/if}
          <Textarea
            id="embeddings-input"
            class={split ? "h-20 resize-none @3xl:h-24" : "h-20 resize-none @3xl:h-48"}
            placeholder="Text to embed..."
            bind:value={input}
            readonly={isLoading && !auto}
            onkeydown={handleKeyDown}
          />
        </div>

        {#if split}
          <div class="flex flex-col gap-2">
            <Label for="embeddings-comparison">Embedding B</Label>
            <Textarea
              id="embeddings-comparison"
              class="h-20 resize-none @3xl:h-24"
              placeholder="Text to compare..."
              bind:value={comparisonDraft}
              readonly={isLoading && !auto}
              onkeydown={handleKeyDown}
            />
          </div>
        {/if}

        <div class="flex flex-col gap-1">
          <div class="flex flex-wrap items-center gap-2 motion-safe:transition-opacity" class:opacity-50={showProgress}>
            <Button onclick={submit} disabled={!hasInput} aria-disabled={isLoading || undefined} aria-keyshortcuts="Shift+Enter">
              Embed
            </Button>
            <Button variant="outline" onclick={embedRandom} aria-disabled={isLoading || undefined}>Random</Button>
            <Button variant="outline" onclick={clear} disabled={isCleared} aria-disabled={isLoading || undefined}>Clear</Button>
          </div>

          <div class="flex min-h-7 items-center gap-2">
            {#if showProgress}
              <span class="text-muted-foreground flex items-center gap-2 text-sm" role="status">
                <LoaderCircle class="size-4 motion-safe:animate-spin" aria-hidden="true" />
                Embedding…
              </span>
              <Button variant="ghost" size="sm" onclick={cancel}>Cancel</Button>
            {:else if $error}
              <span class="text-destructive text-sm">{$error}</span>
            {:else if result}
              <span class="text-muted-foreground text-sm">
                {result.vector.length} dimensions{#if result.usage}, {result.usage.total_tokens} tokens{/if}
              </span>
            {:else if !$selectedModelStore}
              <span class="text-muted-foreground text-sm">Select a model first</span>
            {/if}
          </div>
        </div>
      {/if}
    </div>

    <div class="flex min-w-0 flex-1 flex-col" aria-busy={isLoading}>
      {#if !$hasListedModels}
        <EmptyState message="No models configured. Add models to your configuration to use embeddings." />
      {:else}
        <Tabs bind:value={$viewStore} class="flex-1">
          <div class="flex items-center gap-2">
            <TabsList variant="line" class="min-w-0 flex-1 justify-start">
              <TabsTrigger value="art" class="flex-none px-2">Visualization</TabsTrigger>
              <TabsTrigger value="matrix" class="flex-none px-2">Matrix</TabsTrigger>
              <TabsTrigger value="numbers" class="flex-none px-2">Numbers</TabsTrigger>
            </TabsList>
            {#if result}
              <Button variant="outline" size="sm" aria-label={split ? "Copy embedding A JSON" : "Copy JSON"} onclick={copyVector}>
                {#if copied}
                  <Check class="size-3.5" />
                {:else}
                  <Copy class="size-3.5" />
                {/if}
                <span class="hidden @md:inline">{copied ? "Copied" : "Copy JSON"}</span>
              </Button>
            {/if}
          </div>
          <TabsContent value="matrix" class="flex flex-col pt-2">
            {#if $viewStore === "matrix"}
              {#if result}
                <EmbeddingMatrix vector={result.vector} />
              {:else}
                {@render emptyResult()}
              {/if}
            {/if}
          </TabsContent>
          <TabsContent value="art" class="flex flex-col pt-2">
            {#if $viewStore === "art"}
              {#if result || split}
                <EmbeddingArt
                  artwork={result?.artwork}
                  hasComparison={Boolean(comparisonInput && result?.comparison)}
                  {split}
                  loading={showProgress}
                  comparisonLoading={showProgress && Boolean(comparisonInput)}
                />
              {:else}
                {@render emptyResult()}
              {/if}
            {/if}
          </TabsContent>
          <TabsContent value="numbers" class="flex flex-col pt-2">
            {#if $viewStore === "numbers"}
              {#if result}
                <div class="relative min-h-72 flex-1">
                  <div class="absolute inset-0 overflow-y-auto pr-2">
                    <div class="grid grid-cols-[repeat(auto-fill,minmax(9ch,1fr))] gap-x-[1ch] gap-y-1 text-right font-mono text-sm tabular-nums">
                      {#each result.vector as value, i (i)}
                        <span class="hover:bg-muted rounded-sm" title="[{i}] {value}">{formatEmbeddingValue(value)}</span>
                      {/each}
                    </div>
                  </div>
                </div>
              {:else}
                {@render emptyResult()}
              {/if}
            {/if}
          </TabsContent>
        </Tabs>
      {/if}
    </div>
  </div>
</div>
