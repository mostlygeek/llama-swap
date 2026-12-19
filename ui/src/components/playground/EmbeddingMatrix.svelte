<script lang="ts">
  import { matrixColumns, matrixIntensities } from "../../lib/embeddingMatrix";

  let { vector }: { vector: number[] } = $props();

  let canvas = $state<HTMLCanvasElement | null>(null);
  let selected = $state<number | null>(null);

  let columns = $derived(matrixColumns(vector.length));
  let rows = $derived(Math.ceil(vector.length / columns));
  let paneWidth = $state(0);
  let paneHeight = $state(0);
  // As large as fits both ways with square cells.
  let cellSize = $derived(Math.min(paneWidth / columns, paneHeight / Math.max(1, rows)));
  let cell = $derived(
    selected === null ? null : { index: selected, column: selected % columns, row: Math.floor(selected / columns) }
  );

  $effect(() => {
    const context = canvas?.getContext("2d");
    if (!context || vector.length === 0) return;
    const image = context.createImageData(columns, rows);
    matrixIntensities(vector).forEach((intensity, i) => {
      // Zero is transparent, so the theme's surface is the neutral midpoint.
      const [r, g, b] = intensity < 0 ? [42, 120, 214] : [227, 73, 72];
      image.data.set([r, g, b, Math.round(Math.abs(intensity) * 255)], i * 4);
    });
    context.putImageData(image, 0, 0);
    selected = null;
  });

  function select(event: PointerEvent) {
    const box = (event.currentTarget as HTMLElement).getBoundingClientRect();
    const column = Math.floor(((event.clientX - box.left) / box.width) * columns);
    const row = Math.floor(((event.clientY - box.top) / box.height) * rows);
    const index = row * columns + column;
    const inside = column >= 0 && column < columns && row >= 0 && index < vector.length;
    selected = inside ? index : null;
  }

  function leave(event: PointerEvent) {
    // Lifting a finger also counts as leaving; keep a tapped cell's value up.
    if (event.pointerType === "mouse") selected = null;
  }
</script>

<div class="relative min-h-72 flex-1" bind:clientWidth={paneWidth} bind:clientHeight={paneHeight}>
  <div
    class="bg-muted absolute inset-0 m-auto rounded-md"
    style:width="{columns * cellSize}px"
    style:height="{rows * cellSize}px"
  >
    <canvas
      bind:this={canvas}
      width={columns}
      height={rows}
      class="block size-full rounded-md cursor-crosshair [image-rendering:pixelated]"
      aria-label="Embedding values as a {columns} by {rows} matrix"
      onpointerdown={select}
      onpointermove={select}
      onpointerleave={leave}
    ></canvas>
    {#if cell}
      <div
        class="border-foreground pointer-events-none absolute border-2"
        style:left="{(cell.column / columns) * 100}%"
        style:top="{(cell.row / rows) * 100}%"
        style:width="{100 / columns}%"
        style:height="{100 / rows}%"
      ></div>
      <!-- Shifted left in proportion to the column, so it never leaves the matrix sideways. -->
      <div
        class="bg-popover text-popover-foreground pointer-events-none absolute z-10 rounded-md border px-2 py-1 font-mono text-xs whitespace-nowrap shadow-md"
        style:left="{((cell.column + 0.5) / columns) * 100}%"
        style:top="{((cell.row < 4 ? cell.row + 1 : cell.row) / rows) * 100}%"
        style:transform="translate({(-(cell.column + 0.5) / columns) * 100}%, {cell.row < 4 ? '6px' : 'calc(-100% - 6px)'})"
      >
        <span class="text-muted-foreground">[{cell.index}]</span>
        {vector[cell.index]}
      </div>
    {/if}
  </div>
</div>
<div class="text-muted-foreground mt-2 flex items-center justify-center gap-1.5 text-xs">
    negative
      <span class="bg-muted h-2 w-16 rounded-sm" style:background-image="linear-gradient(to right, rgb(42 120 214), rgb(42 120 214 / 0) 50%, rgb(227 73 72 / 0) 50%, rgb(227 73 72))"></span>
    positive
</div>
