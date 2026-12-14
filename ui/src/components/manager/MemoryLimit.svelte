<script lang="ts">
  import * as Switch from "$lib/components/ui/switch";
  import { Input } from "$lib/components/ui/input";
  import { detectionLabel } from "$lib/managerSettings";
  let {
    name,
    value = $bindable(),
    detected,
    device,
  }: { name: string; value: number; detected?: number; device?: string } = $props();
  let previous = $state<number>();
  // Detected sizes are exact byte counts; one decimal is enough to read and edit.
  let shown = $derived(detected ? Math.round(detected * 10) / 10 : undefined);
  function toggle(auto: boolean) {
    if (auto && value > 0) previous = value;
    value = auto ? 0 : previous || shown || NaN;
  }
</script>

<div class="min-w-0 space-y-2">
  <label class="grid gap-1.5 text-sm font-medium">
    {name} (GiB)
    <Input
      type="number"
      min="0"
      step="any"
      disabled={value === 0}
      value={value === 0 ? shown : Number.isFinite(value) ? value : undefined}
      placeholder={value === 0 ? "Unknown" : "Enter a limit"}
      oninput={(e) => (value = e.currentTarget.valueAsNumber)}
    />
  </label>
  <div class="flex items-center gap-2">
    <Switch.Root size="sm" id={"manager-auto-" + name} checked={value === 0} onCheckedChange={toggle} />
    <label for={"manager-auto-" + name} class="text-xs text-muted-foreground">{detectionLabel(detected, device)}</label>
  </div>
</div>
