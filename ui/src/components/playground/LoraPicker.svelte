<script lang="ts">
  import { tick } from "svelte";
  import * as Combobox from "$lib/components/ui/combobox/index.js";

  interface Props {
    loras: { name: string; path: string }[];
    onAdd: (path: string) => void;
  }

  let { loras, onAdd }: Props = $props();
  let open = $state(false);
  let query = $state("");
  let selected = $state("");
  let search = $derived(query.trim().toLowerCase());
  let visible = $derived(loras.filter(lora => lora.name.toLowerCase().includes(search)));

  async function add(path: string) {
    if (!path) return;
    onAdd(path);
    // Let Bits UI finish selecting before resetting this add-only picker.
    await tick();
    selected = "";
  }
</script>

<div class="relative min-w-0 flex-1">
  <Combobox.Root
    type="single"
    bind:open
    bind:value={selected}
    inputValue={query}
    onOpenChange={(next) => { if (!next) query = ""; }}
    onValueChange={add}
    items={visible.map(lora => ({ value: lora.path, label: lora.name }))}
  >
    <Combobox.Input
      aria-label="Add a LoRA"
      placeholder="Add a LoRA..."
      autocomplete="off"
      spellcheck={false}
      clearOnDeselect
      onclick={() => (open = true)}
      oninput={(event) => {
        query = event.currentTarget.value;
        open = true;
      }}
    />
    <Combobox.Trigger aria-label="Show LoRAs" />
    <Combobox.Content>
      {#each visible as lora (lora.path)}
        <Combobox.Item value={lora.path} label={lora.name} />
      {:else}
        <div class="px-3 py-3 text-sm text-muted-foreground" role="status">
          {loras.length ? "No matching LoRAs" : "All LoRAs added"}
        </div>
      {/each}
    </Combobox.Content>
  </Combobox.Root>
</div>
