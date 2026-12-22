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

        return `
          <div class="card fleet-peer fleet-peer--${p.status}">
            <div class="fleet-peer-head">
              <span class="fleet-status fleet-status--${p.status}" title="${escapeHtml(p.status)}">${STATUS_LABEL[p.status] || escapeHtml(p.status)}</span>
              <span class="fleet-id">${escapeHtml(p.id)}</span>
              ${p.version ? `<span class="fleet-version">${escapeHtml(p.version)}</span>` : ""}
            </div>
            ${detail}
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
