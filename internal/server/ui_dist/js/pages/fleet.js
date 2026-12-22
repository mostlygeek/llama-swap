// Fleet page: live status and stats for every configured peer (issue #31).
// The backend probes the peers server-side (peer API keys never reach the
// browser) and caches the round for a few seconds; the page polls on top of
// that.
import { el, cleanupAll } from "../dom.js";
import { getFleet } from "../api.js";
import { connectionState } from "../theme.js";

const nf = new Intl.NumberFormat();
const POLL_MS = 10000;

const STATUS_LABEL = {
  live: "Live",
  upstream: "Upstream",
  unreachable: "Unreachable",
};

function formatCompact(n) {
  if (!Number.isFinite(n)) return "0";
  if (Math.abs(n) >= 1e9) return (n / 1e9).toFixed(1) + "G";
  if (Math.abs(n) >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (Math.abs(n) >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return String(n ?? 0);
}

function escapeHtml(s) {
  return String(s)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}


// ── sparkline helpers (#31 round 2) ────────────────────────────────────────

// sparkSVG renders a small line chart for a values series. The current value
// is the label; `max` pins the scale (for memory/percent/temperature series).
function sparkSVG(values, max, unit) {
  if (!values || values.length < 2) return "";
  const W = 220;
  const H = 44;
  const peak = max > 0 ? max : Math.max(...values, 1);
  const step = W / (values.length - 1);
  const pts = values
    .map((v, i) => `${(i * step).toFixed(1)},${(H - 6 - (Math.min(v, peak) / peak) * (H - 12)).toFixed(1)}`)
    .join(" ");
  const last = values[values.length - 1];
  return `
    <svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" class="fleet-spark-svg">
      <polyline points="${pts}" fill="none" stroke="currentColor" stroke-width="1.5" class="fleet-spark-line"/>
      <circle cx="${W}" cy="${(H - 6 - (Math.min(last, peak) / peak) * (H - 12)).toFixed(1)}" r="2.5" class="fleet-spark-dot"/>
    </svg>
    <div class="fleet-spark-now">${escapeHtml(unit)}</div>`;
}

function sparkCard(title, values, max, unit, extraClass = "") {
  if (!values || values.length < 2) return "";
  return `
    <div class="fleet-spark ${extraClass}">
      <div class="fleet-spark-title">${escapeHtml(title)}</div>
      ${sparkSVG(values, max, unit)}
    </div>`;
}

// perfSeries flattens the peer's /api/performance payload into chart series:
// cpu (avg of per-core utils, %), ram used/total (MB), vram used/total (MB,
// summed across GPUs), gpu util (avg %), and the disk state from the last
// system tick.
function perfSeries(perf) {
  const out = {
    cpu: [], ramUsed: [], ramTotal: null, vramUsed: [], vramTotal: null,
    gpuUtil: [], gpuTemp: [], disk: null,
  };
  if (!perf || !perf.enabled) return out;

  const sys = perf.sys_stats ?? [];
  for (const t of sys) {
    const cores = t.cpu_util_per_core ?? [];
    const avg = cores.length > 0 ? cores.reduce((a, b) => a + b, 0) / cores.length : 0;
    out.cpu.push(avg);
    out.ramUsed.push(t.mem_used_mb ?? 0);
    if (t.mem_total_mb) out.ramTotal = t.mem_total_mb;
    if (t.disk_total_mb || t.disk_free_mb) {
      out.disk = { total: t.disk_total_mb ?? 0, free: t.disk_free_mb ?? 0 };
    }
  }

  // gpu_stats is one snapshot per GPU per tick; fold by timestamp. Temp is
  // averaged over the GPUs that report it: unreported temps serialize as 0
  // (legacyGpuStat.TempC is a plain int), and 0°C is not a real reading
  // (same sentinel convention as performance.js's vram_temp_c > 0).
  const byTs = new Map();
  for (const g of perf.gpu_stats ?? []) {
    const ts = g.timestamp;
    let agg = byTs.get(ts);
    if (!agg) {
      agg = { util: 0, memUsed: 0, memTotal: 0, tempSum: 0, tempN: 0, n: 0 };
      byTs.set(ts, agg);
    }
    agg.util += g.gpu_util_pct ?? 0;
    agg.memUsed += g.mem_used_mb ?? 0;
    agg.memTotal += g.mem_total_mb ?? 0;
    if (g.temp_c > 0) {
      agg.tempSum += g.temp_c;
      agg.tempN += 1;
    }
    agg.n += 1;
  }
  const ticks = [...byTs.entries()].sort((a, b) => new Date(a[0]) - new Date(b[0]));
  for (const [, agg] of ticks) {
    out.gpuUtil.push(agg.n ? agg.util / agg.n : 0);
    out.vramUsed.push(agg.memUsed);
    if (agg.tempN > 0) out.gpuTemp.push(agg.tempSum / agg.tempN);
    if (agg.memTotal) out.vramTotal = agg.memTotal;
  }
  return out;
}

function gb(mb) {
  return (mb / 1024).toFixed(1) + " GB";
}

export function FleetPage() {
  const root = el(`
    <div class="page page-fleet">
      <h2 class="stats-heading">Fleet</h2>
      <p class="fleet-sub" data-sub></p>
      <div class="fleet-totals card" data-totals style="display:none"></div>
      <div class="fleet-grid" data-peers></div>
      <div class="card fleet-empty" data-empty style="display:none">
        <p class="stats-table-hint">No peers configured. Add entries under <code>peers:</code> in the config to see every server in the fleet here.</p>
      </div>
    </div>
  `);

  const subEl = root.querySelector("[data-sub]");
  const totalsEl = root.querySelector("[data-totals]");
  const peersEl = root.querySelector("[data-peers]");
  const emptyEl = root.querySelector("[data-empty]");

  let requestID = 0;

  function statChip(label, value) {
    return `<div class="fleet-chip"><span class="fleet-chip-value">${escapeHtml(value)}</span><span class="fleet-chip-label">${label}</span></div>`;
  }

  function render(data) {
    const peers = data.peers ?? [];
    emptyEl.style.display = peers.length === 0 ? "" : "none";
    subEl.textContent = `${peers.length} peer${peers.length === 1 ? "" : "s"} · probed ${new Date(data.fetched_at).toLocaleTimeString()}`;

    // Request/token totals cover live llama-swap peers only: a
    // non-llama-swap peer has no stats, and each peer carries its own
    // pricing so costs are never summed. The model chip counts every
    // peer's configured models, since those are shown on every card.
    let live = 0, requests = 0, input = 0, output = 0, cached = 0, models = 0;
    for (const p of peers) {
      models += (p.models ?? []).length;
      if (p.status !== "live") continue;
      live++;
      requests += p.stats?.total_requests ?? 0;
      input += p.stats?.total_input_tokens ?? 0;
      output += p.stats?.total_output_tokens ?? 0;
      cached += p.stats?.total_cache_tokens ?? 0;
    }
    if (live > 0) {
      totalsEl.style.display = "";
      totalsEl.innerHTML = [
        statChip("Live peers", `${live}/${peers.length}`),
        statChip("Requests", formatCompact(requests)),
        statChip("Input tokens", formatCompact(input)),
        statChip("Output tokens", formatCompact(output)),
        statChip("Cached tokens", formatCompact(cached)),
        statChip("Configured models", formatCompact(models)),
      ].join("");
    } else {
      totalsEl.style.display = "none";
    }

    if (peers.length === 0) {
      peersEl.innerHTML = "";
      return;
    }

    peersEl.innerHTML = peers
      .map((p) => {
        const s = p.stats ?? {};
        const genSpeed = Array.isArray(s.models) && s.models.length > 0
          ? s.models.map((m) => m.avg_gen_speed ?? m.tokens_per_second).find((v) => Number.isFinite(v) && v > 0)
          : null;

        const modelList = (p.models ?? []).length > 0
          ? `<div class="fleet-models">${(p.models ?? []).slice(0, 8).map((m) => `<span class="fleet-model">${escapeHtml(m)}</span>`).join("")}` +
            (p.models.length > 8 ? `<span class="fleet-model fleet-model-more">+${p.models.length - 8}</span>` : "") + `</div>`
          : `<div class="fleet-models muted">no models</div>`;

        const gpu = p.hardware?.gpus?.length
          ? p.hardware.gpus.map((g) => `${escapeHtml(g.name || g.device || "GPU")}`).join(", ")
          : "";

        const catalog = p.catalog
          ? `<span class="fleet-catalog" title="${escapeHtml(p.catalog.lastError || "")}">catalog: ${escapeHtml(p.catalog.source || "—")}${p.catalog.available ? ` (${p.catalog.available})` : ""}</span>`
          : "";

        const detail = p.status === "live"
          ? `<div class="fleet-stats">
              <span>${formatCompact(s.total_requests ?? 0)} requests</span>
              <span>${formatCompact(s.total_input_tokens ?? 0)} in</span>
              <span>${formatCompact(s.total_output_tokens ?? 0)} out</span>
              <span>${formatCompact(s.total_cache_tokens ?? 0)} cached</span>
              ${genSpeed ? `<span>${genSpeed.toFixed(1)} t/s</span>` : ""}
            </div>`
          : p.status === "unreachable"
            ? `<div class="fleet-error">${escapeHtml(p.error || "unreachable")}</div>`
            : `<div class="fleet-error">not a llama-swap — no stats available</div>`;

        // Hardware trend graphs + disk (live llama-swap peers only). GPU
        // TEMP leads and spans the full row (fleet-spark--wide): five
        // same-size cards would orphan one in the 2-column grid.
        let graphs = "";
        if (p.status === "live") {
          const ser = perfSeries(p.performance);
          const sparkRows = [
            sparkCard("GPU TEMP", ser.gpuTemp, 100, ser.gpuTemp.length ? ser.gpuTemp[ser.gpuTemp.length - 1].toFixed(0) + "°C" : "", "fleet-spark--wide"),
            sparkCard("CPU", ser.cpu, 100, ser.cpu.length ? ser.cpu[ser.cpu.length - 1].toFixed(0) + "%" : ""),
            sparkCard("RAM", ser.ramUsed, ser.ramTotal ?? 0, ser.ramTotal ? `${gb(ser.ramUsed[ser.ramUsed.length - 1])} / ${gb(ser.ramTotal)}` : ""),
            sparkCard("VRAM", ser.vramUsed, ser.vramTotal ?? 0, ser.vramTotal ? `${gb(ser.vramUsed[ser.vramUsed.length - 1])} / ${gb(ser.vramTotal)}` : ""),
            sparkCard("GPU", ser.gpuUtil, 100, ser.gpuUtil.length ? ser.gpuUtil[ser.gpuUtil.length - 1].toFixed(0) + "%" : ""),
          ].join("");
          graphs = `<div class="fleet-sparks">${sparkRows}</div>`;
          if (ser.disk && ser.disk.total > 0) {
            graphs += `<div class="fleet-disk">Disk: ${gb(ser.disk.free)} free of ${gb(ser.disk.total)}</div>`;
          }
        }

        // Loaded models with their process state.
        const loaded = (p.loaded_models ?? []);
        const loadedLine = p.status === "live"
          ? (loaded.length > 0
            ? `<div class="fleet-loaded"><span class="fleet-loaded-label">Loaded:</span>${loaded
                .map((m) => `<span class="fleet-loaded-model" title="${escapeHtml(m.state)}">${escapeHtml(m.model)}</span>`)
                .join("")}</div>`
            : `<div class="fleet-loaded muted">No model loaded</div>`)
          : "";

        return `
          <div class="card fleet-peer fleet-peer--${p.status}">
            <div class="fleet-peer-head">
              <span class="fleet-status fleet-status--${p.status}" title="${escapeHtml(p.status)}">${STATUS_LABEL[p.status] || escapeHtml(p.status)}</span>
              <span class="fleet-id">${escapeHtml(p.id)}</span>
              ${p.version ? `<span class="fleet-version">${escapeHtml(p.version)}</span>` : ""}
            </div>
            ${detail}
            ${graphs}
            ${loadedLine}
            ${gpu ? `<div class="fleet-gpu">${gpu}</div>` : ""}
            ${catalog}
            ${modelList}
          </div>`;
      })
      .join("");
  }

  async function refresh() {
    const id = ++requestID;
    try {
      const data = await getFleet();
      if (id !== requestID) return;
      render(data);
    } catch (err) {
      if (id !== requestID) return;
      console.error("Failed to load fleet status:", err);
      subEl.textContent = "Fleet status unavailable — retrying.";
      emptyEl.style.display = "none";
      peersEl.innerHTML = `<div class="card fleet-error">Failed to load fleet status.</div>`;
    }
  }

  const timer = setInterval(refresh, POLL_MS);
  const subs = [
    connectionState.subscribe((state) => {
      if (state === "connected") refresh();
    }),
  ];

  refresh();

  return {
    el: root,
    destroy() {
      clearInterval(timer);
      cleanupAll(subs);
    },
  };
}
