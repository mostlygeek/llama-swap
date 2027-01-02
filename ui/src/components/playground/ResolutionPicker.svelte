<script module lang="ts">
  function gcd(a: number, b: number): number {
    return b === 0 ? a : gcd(b, a % b);
  }

  function option(width: number, height: number) {
    const divisor = gcd(width, height);
    return { value: `${width}x${height}`, ratio: `${width / divisor}:${height / divisor}` };
  }

  function orientations(sizes: [number, number][]) {
    return [
      { label: "Landscape", options: sizes.map(([w, h]) => option(w, h)) },
      { label: "Portrait", options: sizes.map(([w, h]) => option(h, w)) },
    ];
  }

  const presets = {
    image: [
      { label: "Square", options: [512, 768, 1024, 1536, 2048].map(side => option(side, side)) },
      ...orientations([
        [768, 512], [1024, 768], [1152, 896], [1216, 832],
        [1344, 768], [1536, 1024], [2048, 1152], [2048, 1536], [2560, 1440],
      ]),
    ],
    video: orientations([[832, 480], [1280, 704], [1280, 720], [1344, 768], [1920, 1088]]),
  };
</script>

<script lang="ts">
  import * as Select from "$lib/components/ui/select/index.js";

  interface Props {
    kind: keyof typeof presets;
    value: string;
    allowDefault: boolean;
    onChange: (size: string) => void;
  }

  let { kind, value, allowDefault, onChange }: Props = $props();
</script>

<Select.Root type="single" {value} onValueChange={(v) => v && onChange(v)}>
  <Select.Trigger
    class={kind === "image" ? "h-9 w-40" : "h-9 w-32"}
    aria-label={kind === "image" ? "Image size" : "Video size"}
  >
    {value === "default" ? "Default size" : value}
  </Select.Trigger>
  <Select.Content class="min-w-48">
    {#if allowDefault}
      <Select.Item value="default">Default size</Select.Item>
      <Select.Separator />
    {/if}
    {#each presets[kind] as group, i (group.label)}
      {#if i > 0}<Select.Separator />{/if}
      <Select.Group>
        <Select.Label>{group.label}</Select.Label>
        {#each group.options as size (size.value)}
          <Select.Item value={size.value}>
            {size.value}
            <span class="ml-auto text-muted-foreground tabular-nums">({size.ratio})</span>
          </Select.Item>
        {/each}
      </Select.Group>
    {/each}
  </Select.Content>
</Select.Root>
