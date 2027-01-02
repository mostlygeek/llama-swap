<script module lang="ts">
  import { derived } from "svelte/store";
  import { models } from "../../stores/api";

  const peerByModel = derived(models, ($models) =>
    new Map($models.map(({ id, peerID }) => [id, peerID])),
  );
</script>

<script lang="ts">
  import { link } from "svelte-spa-router";

  interface Props {
    model: string;
    peerID?: string;
  }

  let { model, peerID }: Props = $props();

  let target = $derived.by(() => {
    if (!model || !peerID) return model;
    // Prefer an exact ID, but "remote/foo" can also be a short name on peer "remote".
    if ($peerByModel.get(model) === peerID) return model;
    const qualified = `${peerID}/${model}`;
    return $peerByModel.get(qualified) === peerID ? qualified : undefined;
  });
</script>

{#if target}
  <a href="#/models/{encodeURIComponent(target)}" use:link class="text-primary hover:underline">
    {model}
  </a>
{:else if model}
  {model}
{:else}
  <span class="text-muted-foreground">-</span>
{/if}
