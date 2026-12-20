<script lang="ts">
  import type { Model } from "../lib/types";
  import { pausedModels, setInferencePaused } from "../stores/api";
  import { Loader2, Lock, LockOpen } from "@lucide/svelte";

  let { model }: { model: Model } = $props();

  let pending = $state(false);
  let locked = $derived($pausedModels[model.id] === true);

  async function toggle(): Promise<void> {
    pending = true;
    try {
      await setInferencePaused(!locked, model.id);
    } catch (e) {
      console.error(e);
    } finally {
      pending = false;
    }
  }
</script>

<button
  type="button"
  class="text-muted-foreground hover:bg-accent hover:text-accent-foreground flex size-7 shrink-0 items-center justify-center rounded-md disabled:opacity-50"
  onclick={toggle}
  disabled={pending}
  title={locked ? "Unlock inference for this model" : "Lock inference for this model"}
  aria-label={locked ? `Unlock model ${model.id}` : `Lock model ${model.id}`}
>
  {#if pending}
    <Loader2 class="size-4 animate-spin" />
  {:else if locked}
    <Lock class="size-4" />
  {:else}
    <LockOpen class="size-4" />
  {/if}
</button>
