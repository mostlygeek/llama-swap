<script lang="ts">
  import { onMount } from "svelte";
  import { fetchPerformance } from "../stores/api";
  import { persistentStore } from "../stores/persistent";
  import type { PerfDevice } from "../lib/types";
  import {
    type Points,
    type PerfStore,
    emptyStore,
    mergeResponse,
    seriesKey,
    windowed,
    typicalStep,
    valueAt,
    timeAt,
    current,
    gapOf,
    maxOf,
    rate,
    combine,
    sum,
    mean,
    maximum,
    formatBytes,
    formatUsedTotal,
    formatRate,
    niceMax,
    shortGpuName,
  } from "../lib/perfData";
  import TimeChart, { type AxisTick, type ChartSeries } from "../components/perf/TimeChart.svelte";
  import { limitAtTime } from "../lib/perfCeiling";
  import CpuHeatmap from "../components/perf/CpuHeatmap.svelte";
  import { hoverTime } from "../components/perf/hover";
  import SegmentedControl from "../components/SegmentedControl.svelte";
  import * as Card from "$lib/components/ui/card/index.js";
  import { Button } from "$lib/components/ui/button/index.js";
  import { Play, PowerOff } from "@lucide/svelte";

  const WINDOWS = [
    { label: "5m", ms: 5 * 60_000 },
    { label: "15m", ms: 15 * 60_000 },
    { label: "1h", ms: 60 * 60_000 },
  ] as const;
  const POLL_MS = 5000;
  const KEEP_MS = 61 * 60_000;

  const selectedWindow = persistentStore("perf-window", 0);
  let store = $state<PerfStore>(emptyStore());
  let loaded = $state(false);
  let disabled = $state(false);
  // monitors paused until a model loads (unless disableIdlePause)
  let waitingForModel = $state<string[]>([]);
  let paused = $state(false);
  // server clock minus browser clock, so the window ends at the server's now
  let clockOffset = 0;
  let to = $state(Date.now());
  const from = $derived(to - WINDOWS[Math.min($selectedWindow, WINDOWS.length - 1)].ms);

  async function poll() {
    const resp = await fetchPerformance(store.latest || undefined);
    // a request started before Pause must not move the paused window
    if (!resp || paused) return;
    // keep polling while off, so the page recovers when it is turned on
    disabled = !resp.enabled;
    if (disabled) {
      store = emptyStore();
      loaded = true;
      return;
    }
    waitingForModel = resp.waitingForModel ?? [];
    clockOffset = resp.now - Date.now();
    to = resp.now;
    store = mergeResponse(store, resp, resp.now - KEEP_MS);
    loaded = true;
  }

  let timer: ReturnType<typeof setInterval> | null = null;
  function schedule() {
    if (timer) clearInterval(timer);
    timer = null;
    if (paused || document.hidden) return;
    timer = setInterval(poll, POLL_MS);
  }

  onMount(() => {
    poll();
    schedule();
    const onVisibility = () => {
      if (!document.hidden && !paused) poll();
      schedule();
    };
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      if (timer) clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisibility);
      hoverTime.set(null);
    };
  });

  function togglePause() {
    paused = !paused;
    if (!paused) {
      to = Date.now() + clockOffset;
      poll();
    }
    schedule();
  }

  // --- series access ---

  function pts(device: string, metric: string): Points {
    return windowed(store.series.get(seriesKey(device, metric)), from);
  }

  const devices = $derived([...store.devices.values()]);
  const byKind = (kind: string) =>
    devices.filter((d) => d.kind === kind).sort((a, b) => a.index - b.index || a.id.localeCompare(b.id));
  const gpus = $derived(byKind("gpu"));
  const cpus = $derived(byKind("cpu"));
  // virtual interfaces carry traffic that is also counted on a physical one
  // (Windows names them "Tailscale" and, for Hyper-V and WSL, "vEthernet (...)")
  const VIRTUAL_NET = /^(lo$|docker|veth|br-|virbr|cni|flannel|cali|vxlan|tailscale|wg|tun|tap|zt)/i;
  const nets = $derived.by(() => {
    const all = byKind("net");
    const physical = all.filter((d) => !VIRTUAL_NET.test(d.name));
    return physical.length ? physical : all.filter((d) => d.name !== "lo");
  });

  // break lines where readings are missing for more than 2.5 intervals
  // of the fastest series; slower series use their own interval (gapOf)
  const step = $derived.by(() => {
    let min = 0;
    for (const s of store.series.values()) {
      const st = typicalStep(s);
      if (st > 0 && (min === 0 || st < min)) min = st;
    }
    return min || POLL_MS;
  });
  const maxGap = $derived(step * 2.5);

  /** The latest value, or undefined once it is too old, e.g. a stopped monitor. */
  const latest = (p: Points) => current(p, to, gapOf(p, maxGap));

  /** The value at the hovered time, or the latest. */
  function readout(p: Points): number | undefined {
    return $hoverTime !== null ? valueAt(p, $hoverTime, gapOf(p, maxGap)) : latest(p);
  }

  // A GPU whose monitor waits for a model has no current value, even before
  // its last readings go stale; hovering still shows history. GPUs read by
  // monitors that keep running are not affected.
  const waiting = $derived(new Set(waitingForModel));
  // A reading is hidden only when the monitor that produces it waits for a
  // model. Different metrics of the same GPU come from different monitors
  // (e.g. gpu.util from nvidia-smi, gpu.pcie.rx from dmon), so a paused
  // dmon must not hide the live nvidia-smi readings and vice versa.
  const waitsOn = (id: string, metric: string) =>
    waiting.has(store.series.get(seriesKey(id, metric))?.source ?? "");
  const gpuLive = (r: GpuRow, metric: string, p: Points) =>
    waitsOn(r.dev.id, metric) ? undefined : latest(p);
  const gpuReadout = (r: GpuRow, p: Points, metric: string) =>
    $hoverTime === null && waitsOn(r.dev.id, metric) ? undefined : readout(p);

  const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  function ago(t: number): string {
    const s = Math.max(0, Math.round((to - t) / 1000));
    if (s < 60) return `${s}s ago`;
    const m = Math.floor(s / 60);
    return `${m}m ${(s % 60).toString().padStart(2, "0")}s ago`;
  }

  // --- GPUs ---

  interface GpuRow {
    dev: PerfDevice;
    util: Points;
    memUsed: Points;
    memTotal: number | undefined;
    power: Points;
    powerLimit: Points;
    temp: Points;
    memTemp: Points;
    fan: Points;
    pcieRx: Points;
    pcieTx: Points;
    /** negotiated PCIe link line rate in MB/s, or undefined */
    pcieLimit: Points;
    /** negotiated PCIe link generation, e.g. 3, or undefined */
    pcieGen: number | undefined;
    /** negotiated PCIe link lane count, e.g. 8, or undefined */
    pcieWidth: number | undefined;
    /** its monitor is stopped until a model loads */
    off: boolean;
  }

  const GPU_METRICS = ["gpu.util", "gpu.mem.used", "gpu.power", "gpu.temp", "gpu.mem.temp", "gpu.fan", "gpu.pcie.rx"];
  const gpuWaits = (id: string) =>
    GPU_METRICS.some((m) => waiting.has(store.series.get(seriesKey(id, m))?.source ?? ""));

  const gpuRows = $derived<GpuRow[]>(
    gpus.map((dev) => ({
      dev,
      util: pts(dev.id, "gpu.util"),
      memUsed: pts(dev.id, "gpu.mem.used"),
      memTotal: latest(pts(dev.id, "gpu.mem.total")),
      power: pts(dev.id, "gpu.power"),
      powerLimit: pts(dev.id, "gpu.power.limit"),
      temp: pts(dev.id, "gpu.temp"),
      memTemp: pts(dev.id, "gpu.mem.temp"),
      fan: pts(dev.id, "gpu.fan"),
      pcieRx: pts(dev.id, "gpu.pcie.rx"),
      pcieTx: pts(dev.id, "gpu.pcie.tx"),
      pcieLimit: pts(dev.id, "gpu.pcie.limit"),
      pcieGen: latest(pts(dev.id, "gpu.pcie.gen")),
      pcieWidth: latest(pts(dev.id, "gpu.pcie.width")),
      off: gpuWaits(dev.id),
    })),
  );

  // any GPU paused while idle; before the first GPU reading only the
  // monitor names tell, and sysmon reads no GPUs
  const gpuOff = $derived(
    gpuRows.length ? gpuRows.some((r) => r.off) : waitingForModel.some((m) => m !== "sysmon"),
  );

  const has = (f: (r: GpuRow) => Points) => gpuRows.some((r) => f(r).t.length > 0);
  const cols = $derived({
    util: has((r) => r.util),
    mem: has((r) => r.memUsed),
    power: has((r) => r.power),
    temp: has((r) => r.temp) || has((r) => r.memTemp),
    memTemp: has((r) => r.memTemp),
    fan: has((r) => r.fan),
    pcie: has((r) => r.pcieRx) || has((r) => r.pcieTx),
  });
  const colCount = $derived(Object.entries(cols).filter(([k, v]) => v && k !== "memTemp").length);

  // shared scales, so rows compare at a glance
  const powerMax = $derived(niceMax(Math.max(50, ...gpuRows.map((r) => maxOf(r.power) ?? 0))));
  const tempMax = $derived(Math.max(90, ...gpuRows.map((r) => Math.max(maxOf(r.memTemp) ?? 0, maxOf(r.temp) ?? 0) + 5)));
  const TEMP_MIN = 20;

  const gpuSummary = $derived.by(() => {
    let used = 0;
    let total = 0;
    let power = 0;
    let havePower = false;
    for (const r of gpuRows) {
      // each reading counts only while the monitor that produces it runs,
      // so a paused dmon does not drop live nvidia-smi memory and power
      if (!waitsOn(r.dev.id, "gpu.mem.used")) {
        used += latest(r.memUsed) ?? 0;
        total += r.memTotal ?? 0;
      }
      const p = gpuLive(r, "gpu.power", r.power);
      if (p !== undefined) {
        power += p;
        havePower = true;
      }
    }
    const names = new Set(gpuRows.map((r) => shortGpuName(r.dev.name)));
    return {
      label: names.size === 1 ? `${gpuRows.length} × ${[...names][0]}` : `${gpuRows.length} GPUs`,
      mem: total > 0 ? formatUsedTotal(used, total) : null,
      power: havePower ? `${power.toFixed(0)} W` : null,
    };
  });

  const fmtPct = (v: number | undefined) => (v === undefined ? "–" : `${v.toFixed(0)}`);
  const fmtNum = (v: number | undefined, d = 0) => (v === undefined ? "–" : v.toFixed(d));

  // --- system ---

  const corePts = $derived(cpus.map((d) => pts(d.id, "cpu.util")));
  const cpuAvg = $derived(combine(corePts, mean));
  const cpuMax = $derived(combine(corePts, maximum));
  let hoverCore = $state<number | null>(null);

  const memUsed = $derived(pts("system", "mem.used"));
  const memTotal = $derived(latest(pts("system", "mem.total")));
  const memFree = $derived(pts("system", "mem.free"));
  const memAvail = $derived(pts("system", "mem.available"));
  // used + reclaimable cache + free = total, so the bands stack to the total:
  // apps are used, cache is available - free, the rest is free
  const memCacheTop = $derived<Points>(
    memTotal && memAvail.t.length
      ? { t: memFree.t, v: memFree.v.map((f) => memTotal - f) }
      : { t: [], v: [] },
  );
  const memBreakdown = $derived.by(() => {
    const used = readout(memUsed);
    const free = readout(memFree);
    const avail = readout(memAvail);
    return {
      used,
      cache: avail !== undefined && free !== undefined ? Math.max(0, avail - free) : undefined,
      // Windows reports no free memory apart from the cache, only available
      free: memFree.t.length ? free : avail,
    };
  });
  const swapUsed = $derived(pts("system", "swap.used"));
  const swapTotal = $derived(latest(pts("system", "swap.total")));
  const load1 = $derived(pts("system", "load.1m"));
  const load5 = $derived(pts("system", "load.5m"));
  const load15 = $derived(pts("system", "load.15m"));
  const loadMax = $derived(niceMax(Math.max(cpus.length || 1, maxOf(load1) ?? 0, maxOf(load15) ?? 0)));

  // rates need the point before the window too, windowed() keeps one
  const netRecv = $derived(combine(nets.map((d) => rate(pts(d.id, "net.recv"))), sum));
  const netSent = $derived(combine(nets.map((d) => rate(pts(d.id, "net.sent"))), sum));
  // received is drawn below zero
  const netRecvDown = $derived<Points>({ t: netRecv.t, v: netRecv.v.map((v) => -v) });
  const netMax = $derived(niceMax(Math.max(1000, maxOf(netRecv) ?? 0, maxOf(netSent) ?? 0)));

  const C1 = "var(--perf-1)";
  const C2 = "var(--perf-2)";
  const C3 = "var(--perf-3)";
  const one = (points: Points, fill = true): ChartSeries[] => [{ points, color: C1, fill }];

  // PCIe cell: rx and tx are the same throughput data on two aligned axes —
  // percent of the negotiated link line rate on the left, raw MB/s on the
  // right, so 100% sits exactly at the ceiling. Both axes use the same
  // fractions, so the tick rows line up.
  // With a measured ceiling the left axis shows percent of the link; without
  // one (pcieMax is observed traffic, not a limit) the percent axis is left
  // out so an unknown capacity never looks measured. Fallback ceilings below
  // 10 MB/s get one decimal so adjacent ticks stay distinguishable.
  const pcieTicks = (ceiling: number, hasLimit: boolean): { left: AxisTick[]; right: AxisTick[] } => ({
    left: hasLimit ? [0, 0.5, 1].map((f) => ({ at: f * ceiling, label: `${Math.round(f * 100)}%` })) : [],
    right: [0, 0.5, 1].map((f) => ({ at: f * ceiling, label: fmtNum(f * ceiling, ceiling < 10 ? 1 : 0) })),
  });
  const limitLatest = (r: GpuRow) => latest(r.pcieLimit);
  const pcieMax = $derived(niceMax(Math.max(1, ...gpuRows.map((r) => limitLatest(r) ?? Math.max(maxOf(r.pcieRx) ?? 0, maxOf(r.pcieTx) ?? 0)))));
  const pciePct = (v: number | undefined, ceiling: number) => (v === undefined ? undefined : (v / ceiling) * 100);
  // The ceiling is a time series: match it to the sample being read so a
  // link that re-trained does not retroactively change past percentages.
  // A timestamp query is exact: only a limit point recorded at the
  // sample's time counts, so a sample whose own limit was omitted never
  // borrows a neighbouring one's ceiling.
  const ceilingAt = (r: GpuRow, t: number | null): number | undefined => {
    return t === null ? latest(r.pcieLimit) : limitAtTime(r.pcieLimit, t);
  };

</script>

<div class="perf-root space-y-4 pb-8">
  <!-- header -->
  <div class="flex flex-wrap items-center justify-between gap-2">
    <div class="flex items-baseline gap-3">
      <h2 class="text-xl font-semibold text-foreground">Performance</h2>
      {#if $hoverTime !== null}
        <span class="text-sm tabular-nums text-muted-foreground">
          {timeFmt.format($hoverTime)} · {ago($hoverTime)}
        </span>
      {/if}
    </div>
    <div class="flex items-center gap-2">
      <SegmentedControl items={WINDOWS} selected={$selectedWindow} onSelect={(i) => ($selectedWindow = i)} />
      <Button variant="outline" size="sm" onclick={togglePause} title={paused ? "Resume updates" : "Pause updates"}>
        {#if paused}
          <Play /> Paused
        {:else}
          <span class="relative mr-0.5 flex size-2">
            <span class="absolute inline-flex size-full animate-ping rounded-full bg-[var(--perf-1)] opacity-60"></span>
            <span class="relative inline-flex size-2 rounded-full bg-[var(--perf-1)]"></span>
          </span>
          Live
        {/if}
      </Button>
    </div>
  </div>

  {#if !loaded}
    <Card.Root class="p-6 text-sm text-muted-foreground">Loading…</Card.Root>
  {:else if disabled}
    <Card.Root class="p-6 text-sm text-muted-foreground">
      Performance monitoring is turned off (<code>performance.disabled: true</code> in the config).
    </Card.Root>
  {:else}
    <!-- GPUs -->
    <section class="space-y-2">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h3 class="text-sm font-semibold uppercase tracking-wide text-muted-foreground">GPU</h3>
        {#if gpuRows.length}
          <span class="text-sm text-foreground">{gpuSummary.label}</span>
          {#if gpuSummary.mem}<span class="text-sm tabular-nums text-muted-foreground">{gpuSummary.mem}</span>{/if}
          {#if gpuSummary.power}<span class="text-sm tabular-nums text-muted-foreground">{gpuSummary.power}</span>{/if}
        {/if}
        {#if gpuOff}
          <span class="flex items-center gap-1 self-center text-xs text-muted-foreground" role="status">
            <PowerOff class="size-3.5" />
            GPU monitoring paused, no models loaded
          </span>
        {/if}
      </div>

      {#if gpuRows.length === 0}
        {#if !gpuOff}
          <Card.Root class="p-4 text-sm text-muted-foreground">
            No GPU readings. Check the llama-swap logs for monitor errors.
          </Card.Root>
        {/if}
      {:else}
        <Card.Root class="gap-0 py-0">
          <div class="gpu-grid" style:--cols={colCount}>
            <!-- column headers, wide screens only -->
            <div class="gpu-head">
              <div></div>
              {#if cols.util}<div>Utilization <span class="unit">%</span></div>{/if}
              {#if cols.mem}<div>Memory</div>{/if}
              {#if cols.power}<div>Power <span class="unit">W</span></div>{/if}
              {#if cols.temp}
                <div class="flex items-center gap-2">
                  Temp <span class="unit">°C{#if cols.memTemp}&nbsp;core / memory{/if}</span>
                </div>
              {/if}
              {#if cols.fan}<div>Fan <span class="unit">%</span></div>{/if}
              {#if cols.pcie}
                <div class="flex items-center gap-2">
                  PCIe
                  <span class="legend"><i class="swatch" style:background={C1}></i>rx</span>
                  <span class="legend"><i class="swatch" style:background={C2}></i>tx</span>
                </div>
              {/if}
            </div>

            {#each gpuRows as r (r.dev.id)}
              <!-- dimmed while off: the charts are old readings -->
              <div class={["gpu-row transition-opacity", r.off && "opacity-50"]}>
                <div class="min-w-0">
                  <div class="flex items-baseline gap-2">
                    <span class="whitespace-nowrap text-sm font-semibold tabular-nums">{r.dev.index}</span>
                    <span class="break-words text-sm text-muted-foreground" title={r.dev.name}
                      >{shortGpuName(r.dev.name)}</span
                    >
                  </div>
                  <div class="truncate font-mono text-[10px] text-muted-foreground/70" title={r.dev.id}>
                    {r.dev.id}{#if r.pcieGen && r.pcieWidth}<span class="ml-1.5 whitespace-nowrap"
                      >· PCIe Gen{r.pcieGen} x{r.pcieWidth}</span
                    >{/if}
                  </div>
                </div>

                {#if cols.util}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">Utilization</span>
                      <span class="value">{fmtPct(gpuReadout(r, r.util, "gpu.util"))}<span class="unit">%</span></span>
                    </div>
                    <TimeChart series={one(r.util)} {from} {to} yMax={100} {maxGap} label="GPU utilization" />
                  </div>
                {/if}
                {#if cols.mem}
                  {@const used = gpuReadout(r, r.memUsed, "gpu.mem.used")}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">Memory</span>
                      <span class="value"
                        >{#if used === undefined}–{:else if r.memTotal}{formatUsedTotal(used, r.memTotal).replace(
                            / [GM]iB$/,
                            "",
                          )}<span class="unit">{r.memTotal >= 1024 ** 3 ? "GiB" : "MiB"}</span
                          >{:else}{formatBytes(used)}{/if}</span
                      >
                    </div>
                    <TimeChart
                      series={one(r.memUsed)}
                      {from}
                      {to}
                      yMax={r.memTotal ?? niceMax(maxOf(r.memUsed) ?? 1)}
                      {maxGap}
                      label="GPU memory used"
                    />
                  </div>
                {/if}
                {#if cols.power}
                  {@const power = gpuReadout(r, r.power, "gpu.power")}
                  {@const limit = gpuReadout(r, r.powerLimit, "gpu.power.limit")}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">Power</span>
                      <span class="value"
                        >{fmtNum(power)}{power !== undefined && limit !== undefined ? ` / ${fmtNum(limit)}` : ""}<span
                          class="unit">W</span
                        ></span
                      >
                    </div>
                    <TimeChart series={one(r.power)} {from} {to} yMax={powerMax} {maxGap} label="GPU power" />
                  </div>
                {/if}
                {#if cols.temp}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">Temp</span>
                      <span class="value"
                        >{fmtNum(gpuReadout(r, r.temp, "gpu.temp"))}{#if cols.memTemp}<span class="value-2"
                            >/{fmtNum(gpuReadout(r, r.memTemp, "gpu.mem.temp"))}</span
                          >{/if}<span class="unit">°C</span></span
                      >
                    </div>
                    <TimeChart
                      series={one(r.temp.t.length ? r.temp : r.memTemp, false)}
                      {from}
                      {to}
                      yMin={TEMP_MIN}
                      yMax={tempMax}
                      {maxGap}
                      label="GPU temperature"
                    />
                  </div>
                {/if}
                {#if cols.fan}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">Fan</span>
                      <span class="value">{fmtPct(gpuReadout(r, r.fan, "gpu.fan"))}<span class="unit">%</span></span>
                    </div>
                    <TimeChart series={one(r.fan, false)} {from} {to} yMax={100} {maxGap} label="GPU fan speed" />
                  </div>
                {/if}
                {#if cols.pcie}
                  {@const rx = gpuReadout(r, r.pcieRx, "gpu.pcie.rx")}
                  {@const tx = gpuReadout(r, r.pcieTx, "gpu.pcie.tx")}
                  <!-- Match the ceiling to the throughput sample being read,
                  not the raw pointer time: the readout shows the nearest rx
                  sample, which can be at a different time, and looking the
                  limit up at that sample's time keeps a sample with no
                  ceiling of its own from picking up a neighbouring one. -->
                  {@const rxTime = $hoverTime === null ? null : timeAt(r.pcieRx, $hoverTime, gapOf(r.pcieRx, maxGap))}
                  {@const hoverCeiling = rxTime === undefined ? undefined : ceilingAt(r, rxTime)}
                  {@const hasLimit = hoverCeiling !== undefined}
                  {@const ceiling = hoverCeiling ?? pcieMax}
                  <!-- The plot scale is kept separate from the hovered ceiling:
                  it covers the latest real ceiling and the visible traffic,
                  so moving the pointer does not rescale the chart and older
                  peaks do not flatten when the link re-trained lower. -->
                  {@const liveCeiling = latest(r.pcieLimit)}
                  {@const scaleCeiling = liveCeiling ?? pcieMax}
                  {@const scale = niceMax(Math.max(scaleCeiling, maxOf(r.pcieRx) ?? 0, maxOf(r.pcieTx) ?? 0))}
                  {@const ticks = pcieTicks(scaleCeiling, liveCeiling !== undefined)}
                  <div class="cell">
                    <div class="readout">
                      <span class="cell-label">PCIe</span>
                      {#if hasLimit}
                        <span class="value"
                          ><span class="pcie-dir" style:color={C1}>rx</span> {fmtPct(pciePct(rx, ceiling))}<span
                            class="unit">%</span
                          >{#if tx !== undefined}<span class="pcie-dir pcie-dir-2" style:color={C2}>tx</span>
                          {fmtPct(pciePct(tx, ceiling))}<span class="unit">%</span>{/if}</span
                        >
                      {/if}
                      <span class="value value-raw"
                        >{fmtNum(rx)}{#if tx !== undefined}<span class="value-2"> / {fmtNum(tx)}</span>{/if}<span
                          class="unit">MB/s</span
                        ></span
                      >
                    </div>
                    <TimeChart
                      series={[
                        { points: r.pcieRx, color: C1, fill: true },
                        { points: r.pcieTx, color: C2, thin: true },
                      ]}
                      {from}
                      {to}
                      yMax={scale}
                      {maxGap}
                      label="GPU PCIe throughput, percent of link line rate and MB/s"
                      leftTicks={ticks.left}
                      rightTicks={ticks.right}
                    />
                  </div>
                {/if}
              </div>
            {/each}
          </div>
        </Card.Root>
      {/if}
    </section>

    <!-- System -->
    <section class="space-y-2">
      <div class="flex flex-wrap items-baseline gap-x-3">
        <h3 class="text-sm font-semibold uppercase tracking-wide text-muted-foreground">System</h3>
        {#if cpus.length}<span class="text-sm text-foreground">{cpus.length} cores</span>{/if}
        {#if memTotal}<span class="text-sm text-muted-foreground">{formatBytes(memTotal)} memory</span>{/if}
      </div>

      <div class="flex flex-col gap-3">
        {#if cpus.length}
          <Card.Root class="gap-2 p-4">
            <div class="flex flex-wrap items-baseline justify-between gap-2">
              <div class="flex items-baseline gap-4">
                <span class="text-sm font-medium">CPU</span>
                <span class="stat"><span class="value">{fmtPct(readout(cpuAvg))}<span class="unit">%</span></span> avg</span>
                <span class="stat"
                  ><span class="value">{fmtPct(readout(cpuMax))}<span class="unit">%</span></span> busiest core</span
                >
              </div>
              <div class="flex items-center gap-3">
                {#if hoverCore !== null}
                  <span class="text-xs tabular-nums text-muted-foreground">
                    core {cpus[hoverCore]?.index}: {fmtPct(readout(corePts[hoverCore]))}%
                  </span>
                {/if}
                <span class="legend"><i class="swatch" style:background={C1}></i>avg</span>
                <span class="legend"><i style:background={C1}></i>busiest core</span>
              </div>
            </div>
            <div class="chart-row">
              <div class="axis">
                <span class="top-0">100%</span>
                <span class="bottom-0">0</span>
              </div>
              <div class="min-w-0 flex-1">
                <TimeChart
                  series={[
                    { points: cpuMax, color: C1, thin: true },
                    { points: cpuAvg, color: C1, fill: true },
                  ]}
                  {from}
                  {to}
                  yMax={100}
                  height={40}
                  {maxGap}
                  label="CPU average and busiest core"
                />
              </div>
            </div>
            <div class="chart-row">
              <div class="axis">
                <span class="top-0">core 0</span>
                <span class="bottom-0">{cpus.length - 1}</span>
              </div>
              <div class="min-w-0 flex-1">
                <CpuHeatmap cores={corePts} {from} {to} {maxGap} bind:hoverCore />
              </div>
            </div>
          </Card.Root>
        {/if}

        <Card.Root class="gap-2 p-4">
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <div class="flex items-baseline gap-4">
              <span class="text-sm font-medium">Memory</span>
              <span class="stat">
                {#if memTotal && memBreakdown.used !== undefined}
                  <span class="value">{formatUsedTotal(memBreakdown.used, memTotal)}</span> used
                {:else}–{/if}
              </span>
            </div>
            <div class="flex flex-wrap items-center gap-x-3 gap-y-1 tabular-nums">
              <span class="legend" title="Memory programs are using, including llama-swap and the models it runs"
                ><i class="swatch" style:background={C1}></i>apps
                <span class="text-foreground"
                  >{memBreakdown.used === undefined ? "–" : formatBytes(memBreakdown.used)}</span
                ></span
              >
              {#if memCacheTop.t.length}
                <span
                  class="legend"
                  title="Page cache and buffers the OS can give back to programs when they need it. Model files read with mmap show up here."
                  ><i class="swatch" style:background={C3}></i>cache
                  <span class="text-foreground"
                    >{memBreakdown.cache === undefined ? "–" : formatBytes(memBreakdown.cache)}</span
                  ></span
                >
              {/if}
              <span class="legend" title="Memory nothing is using"
                ><i class="swatch swatch-empty"></i>free
                <span class="text-foreground"
                  >{memBreakdown.free === undefined ? "–" : formatBytes(memBreakdown.free)}</span
                ></span
              >
              {#if swapTotal}
                <span class="legend">swap <span class="text-foreground">{#if readout(swapUsed) !== undefined}{formatUsedTotal(readout(swapUsed)!, swapTotal)}{:else}–{/if}</span></span>
              {/if}
            </div>
          </div>
          <div class="chart-row">
            <div class="axis">
              {#if memTotal}<span class="top-0">{formatBytes(memTotal)}</span>{/if}
              <span class="bottom-0">0</span>
            </div>
            <div class="min-w-0 flex-1">
              <TimeChart
                series={[
                  { points: memCacheTop, base: memUsed, color: C3, fill: true, fillOpacity: 0.3, thin: true },
                  { points: memUsed, color: C1, fill: true, fillOpacity: 0.35 },
                ]}
                {from}
                {to}
                yMax={memTotal ?? niceMax(maxOf(memUsed) ?? 1)}
                height={72}
                {maxGap}
                refs={memTotal ? [{ value: memTotal }] : []}
                label="Memory used by apps and cache"
              />
            </div>
          </div>
        </Card.Root>

        <!-- Windows has no load average -->
        {#if load1.t.length}
        <Card.Root class="gap-2 p-4">
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <div class="flex items-baseline gap-4">
              <span class="text-sm font-medium">Load</span>
              <span class="stat tabular-nums">
                <span class="value">{fmtNum(readout(load1), 2)}</span>
                {fmtNum(readout(load5), 2)} · {fmtNum(readout(load15), 2)}
              </span>
            </div>
            <div class="flex items-center gap-3">
              <span class="legend"><i style:background={C1}></i>1 min</span>
              <span class="legend"><i style:background={C2}></i>15 min</span>
            </div>
          </div>
          <div class="chart-row">
            <div class="axis">
              <span class="top-0">{loadMax}</span>
              <span class="bottom-0">0</span>
            </div>
            <div class="min-w-0 flex-1">
              <TimeChart
                series={[
                  { points: load15, color: C2, thin: true },
                  { points: load1, color: C1, fill: true },
                ]}
                {from}
                {to}
                yMax={loadMax}
                height={56}
                {maxGap}
                refs={cpus.length ? [{ value: cpus.length, label: `${cpus.length} cores` }] : []}
                label="Load average"
              />
            </div>
          </div>
        </Card.Root>
        {/if}

        <Card.Root class="gap-2 p-4">
          <div class="flex flex-wrap items-baseline justify-between gap-2">
            <div class="flex items-baseline gap-4">
              <span class="text-sm font-medium">Network</span>
              <span class="stat tabular-nums">
                <span class="value">↑ {readout(netSent) === undefined ? "–" : formatRate(readout(netSent)!)}</span>
                sent
              </span>
              <span class="stat tabular-nums">
                <span class="value">↓ {readout(netRecv) === undefined ? "–" : formatRate(readout(netRecv)!)}</span>
                received
              </span>
            </div>
            <div class="flex items-center gap-3">
              <span class="legend"><i class="swatch" style:background={C2}></i>sent</span>
              <span class="legend"><i class="swatch" style:background={C1}></i>received</span>
              <span class="legend">{nets.map((n) => n.name).join(", ")}</span>
            </div>
          </div>
          <div class="chart-row">
            <div class="axis">
              <span class="top-0">↑ {formatRate(netMax)}</span>
              <span class="top-1/2 -translate-y-1/2">0</span>
              <span class="bottom-0">↓ {formatRate(netMax)}</span>
            </div>
            <div class="min-w-0 flex-1">
              <TimeChart
                series={[
                  { points: netSent, color: C2, fill: true, fillTo: 0, fillOpacity: 0.3 },
                  { points: netRecvDown, color: C1, fill: true, fillTo: 0, fillOpacity: 0.3 },
                ]}
                {from}
                {to}
                yMin={-netMax}
                yMax={netMax}
                height={80}
                {maxGap}
                refs={[{ value: 0 }]}
                label="Network throughput, sent above zero and received below"
              />
            </div>
          </div>
        </Card.Root>
      </div>
    </section>
  {/if}
</div>

<style>
  .perf-root {
    /* categorical slots 1 and 2 of the dataviz palette */
    --perf-1: #257de0;
    --perf-2: #f47230;
    --perf-3: #00b894;
    --perf-grid: color-mix(in oklch, var(--foreground) 10%, transparent);
    --perf-ref: color-mix(in oklch, var(--foreground) 22%, transparent);
    --perf-cursor: color-mix(in oklch, var(--foreground) 45%, transparent);
  }
  :global(.dark) .perf-root {
    --perf-1: #338ced;
    --perf-2: #e76624;
    --perf-3: #00a888;
  }

  .gpu-grid {
    display: grid;
  }
  .gpu-head {
    display: none;
  }
  .gpu-row {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.75rem 1rem;
    padding: 0.75rem 1rem;
  }
  .gpu-row > :first-child {
    grid-column: 1 / -1;
  }
  .gpu-row + .gpu-row {
    border-top: 1px solid var(--border);
  }
  .cell {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    min-width: 0;
  }
  .readout {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.5rem;
    /* the PCIe readout carries two nowrap spans; let the raw-rate span wrap
       to a second line instead of overflowing the last grid column */
    flex-wrap: wrap;
  }
  .cell-label {
    font-size: 0.75rem;
    color: var(--muted-foreground);
  }
  .value {
    font-size: 0.875rem;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .value-2 {
    font-weight: 400;
    color: var(--muted-foreground);
  }
  .pcie-dir {
    font-size: 0.65rem;
    font-weight: 700;
  }
  .pcie-dir-2 {
    margin-left: 0.5rem;
  }
  .value-raw {
    font-size: 0.75rem;
    font-weight: 400;
    color: var(--muted-foreground);
  }
  .unit {
    margin-left: 0.125rem;
    font-size: 0.7rem;
    font-weight: 400;
    color: var(--muted-foreground);
  }
  .stat {
    font-size: 0.75rem;
    color: var(--muted-foreground);
  }
  .legend {
    display: inline-flex;
    align-items: center;
    gap: 0.3rem;
    font-size: 0.7rem;
    font-weight: 400;
    color: var(--muted-foreground);
  }
  .legend i {
    display: inline-block;
    width: 0.6rem;
    height: 2px;
    border-radius: 1px;
  }
  .chart-row {
    display: flex;
    gap: 0.5rem;
  }
  .axis {
    position: relative;
    width: 3.75rem;
    flex-shrink: 0;
    font-size: 10px;
    line-height: 1;
    color: var(--muted-foreground);
    font-variant-numeric: tabular-nums;
  }
  .axis span {
    position: absolute;
    right: 0;
    white-space: nowrap;
  }
  .legend i.swatch {
    width: 0.55rem;
    height: 0.55rem;
    border-radius: 2px;
    opacity: 0.6;
  }
  .legend i.swatch-empty {
    opacity: 1;
    border: 1px solid var(--perf-ref);
  }

  @media (min-width: 1024px) {
    .gpu-head,
    .gpu-row {
      display: grid;
      grid-template-columns: 13rem repeat(var(--cols), minmax(0, 1fr));
      gap: 0 1.5rem;
      align-items: end;
    }
    .gpu-head {
      padding: 0.5rem 1rem;
      font-size: 0.75rem;
      color: var(--muted-foreground);
      border-bottom: 1px solid var(--border);
    }
    .gpu-row {
      padding: 0.5rem 1rem;
    }
    .gpu-row > :first-child {
      grid-column: auto;
      align-self: center;
    }
    .cell-label {
      display: none;
    }
  }
</style>
