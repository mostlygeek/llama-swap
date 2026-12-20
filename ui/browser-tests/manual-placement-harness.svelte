<script lang="ts">
  import ManualPlacementPanel from "../src/components/ManualPlacementPanel.svelte";
  import PlacementOverride from "../src/components/playground/PlacementOverride.svelte";
  import { streamChatCompletion } from "../src/lib/chatApi";
  import { playgroundEffectiveInstance } from "../src/stores/manualPlacement";
  import { get } from "svelte/store";
  import { playgroundGPUOverride, playgroundOverrideReset } from "../src/stores/manualPlacement";

  let failure = $state("");
  let sending = $state(false);
  let selectedModel = $state("m");

  async function send() {
    failure = "";
    sending = true;
    playgroundEffectiveInstance.set(null);
    const gpuOverride = get(playgroundGPUOverride);
    playgroundGPUOverride.set("");
    playgroundOverrideReset.update((value) => value + 1);
    try {
      for await (const _chunk of streamChatCompletion(selectedModel, [{ role: "user", content: "hello" }], undefined, {
        gpuOverride,
        onResponse: (response) => playgroundEffectiveInstance.set(response.headers.get("X-Llama-Swap-Instance")),
      })) break;
    } catch (error) {
      failure = error instanceof Error ? error.message : String(error);
    } finally {
      sending = false;
    }
  }
</script>

<main class="space-y-5 p-4">
  <ManualPlacementPanel view="hardware" />
  <ManualPlacementPanel view="models" />
  <section class="max-w-sm space-y-2 rounded-lg border p-4">
    <h2 class="font-semibold">Playground routing</h2>
    <label>Playground model<select aria-label="Playground model" bind:value={selectedModel}><option value="m">m</option><option value="n">n</option></select></label>
    <PlacementOverride model={selectedModel} />
    <button type="button" disabled={sending} onclick={send}>Send test request</button>
    {#if failure}<p role="alert">{failure}</p>{/if}
  </section>
</main>
