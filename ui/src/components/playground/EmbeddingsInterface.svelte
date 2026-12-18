<script lang="ts">
  import { Check, Copy } from "@lucide/svelte";
  import { hasListedModels } from "../../stores/api";
  import { createPlaygroundInterface } from "../../lib/playgroundInterface";
  import { embeddings } from "../../lib/embeddingsApi";
  import { copyText } from "../../lib/clipboard";
  import { isSubmitEnter } from "../../lib/ime";
  import { playgroundStores } from "../../stores/playgroundActivity";
  import ModelSelector from "./ModelSelector.svelte";
  import EmptyState from "../EmptyState.svelte";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Textarea } from "$lib/components/ui/textarea/index.js";

  const iface = createPlaygroundInterface("playground-embeddings-model", playgroundStores.embeddingsLoading);
  const selectedModelStore = iface.selectedModel;
  const loadingStore = iface.busy;
  const error = iface.error;

  const defaultInput = "The quick brown fox jumps over the lazy dog.";
  // How many values the collapsed preview shows. Enough to see the shape of
  // the vector without flooding the panel; Expand reveals the rest.
  const PREVIEW_LENGTH = 16;

  let input = $state(defaultInput);
  let isLoading = $derived($loadingStore);
  let result = $state<{
    vector: number[];
    usage?: { prompt_tokens: number; total_tokens: number };
  } | null>(null);
  let expanded = $state(false);
  let copied = $state(false);
  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  let canSubmit = $derived(Boolean($selectedModelStore) && input.trim() !== "" && !isLoading);

  let visibleValues = $derived.by(() => {
    if (!result) return [];
    return expanded ? result.vector : result.vector.slice(0, PREVIEW_LENGTH);
  });

  function formatValue(value: number): string {
    if (value === 0) return "0";
    // Too small for four decimals to show anything: switch to significant
    // digits so the vector's tail isn't a wall of 0.0000.
    return Math.abs(value) < 0.0001 ? value.toPrecision(3) : value.toFixed(4);
  }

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
    if (!canSubmit) return;

    result = null;
    expanded = false;
    copied = false;

    await iface.run(async (signal) => {
      const response = await embeddings($selectedModelStore, input, signal);
      const entry = response.data?.[0];
      if (!entry) throw new Error("The response contained no embeddings");
      if (!Array.isArray(entry.embedding)) {
        throw new Error("The response contained an invalid embedding vector");
      }
      result = { vector: entry.embedding, usage: response.usage };
    });
  }

  function cancel() {
    iface.cancel();
  }

  function clear() {
    input = defaultInput;
    result = null;
    expanded = false;
    copied = false;
    $error = null;
  }

  function handleKeyDown(e: KeyboardEvent) {
    if (isSubmitEnter(e)) {
      e.preventDefault();
      submit();
    }
  }

  let isCleared = $derived(input === defaultInput && !result && !$error);
</script>

<div class="flex flex-col h-full">
  <div class="shrink-0 flex flex-wrap gap-2 mb-4">
    <ModelSelector
      bind:value={$selectedModelStore}
      placeholder="Select an embedding model..."
      disabled={isLoading}
      match={{ capabilities: ["embeddings"] }}
    />
  </div>

  {#if !$hasListedModels}
    <EmptyState message="No models configured. Add models to your configuration to use embeddings." />
  {:else}
    <Textarea
      class="shrink-0 h-28 resize-none"
      placeholder="Text to embed..."
      bind:value={input}
      disabled={isLoading}
      onkeydown={handleKeyDown}
    />

    <div class="my-4 min-h-0 flex-1 overflow-y-auto">
      {#if result}
        <div class="rounded-lg border">
          <div class="flex flex-wrap items-center gap-2 border-b px-3 py-2">
            <span class="text-sm font-medium">{result.vector.length} dimensions</span>
            <div class="ml-auto flex items-center gap-2">
              <Button variant="outline" size="sm" aria-expanded={expanded} onclick={() => (expanded = !expanded)}>
                {expanded ? "Collapse" : "Expand"}
              </Button>
              <Button variant="outline" size="sm" onclick={copyVector}>
                {#if copied}
                  <Check class="size-3.5" /> Copied
                {:else}
                  <Copy class="size-3.5" /> Copy JSON
                {/if}
              </Button>
            </div>
          </div>
          <div class="p-3 font-mono text-sm break-all">
            [{visibleValues.map(formatValue).join(", ")}{#if !expanded && result.vector.length > PREVIEW_LENGTH}, …{/if}]
          </div>
        </div>
      {:else if isLoading}
        <div class="text-muted-foreground flex h-full items-center justify-center gap-2 text-sm">
          <span class="inline-block h-4 w-4 animate-spin rounded-full border-2 border-current border-t-transparent"></span>
          Embedding...
        </div>
      {/if}
    </div>

    <div class="flex shrink-0 flex-wrap items-center gap-2">
      {#if isLoading}
        <Button variant="destructive" onclick={cancel}>Cancel</Button>
      {:else}
        <Button onclick={submit} disabled={!canSubmit}>Embed</Button>
        <Button variant="outline" onclick={clear} disabled={isCleared}>Clear</Button>
      {/if}

      {#if $error}
        <span class="text-destructive ml-2 text-sm">{$error}</span>
      {:else if result?.usage}
        <span class="text-muted-foreground ml-2 text-sm">{result.usage.total_tokens} tokens</span>
      {/if}
    </div>
  {/if}
</div>
