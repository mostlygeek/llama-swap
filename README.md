# llama-swap (anant's fork)

A personal fork of [llama-swap](https://github.com/mostlygeek/llama-swap) maintained by
[Anant Shrivastava](https://github.com/anantshri) to run his own local inference setup.

**If you are looking for llama-swap, use the upstream project:**
<https://github.com/mostlygeek/llama-swap>. That is the stable, documented, supported
version, with releases, container images, and package-manager installs.

This fork is maintained for Anant's own usage. It is **not guaranteed to work for anyone
else** and is not looked after with other users in mind. The code is public for
reference; issues and pull requests are welcome but may sit untouched.

## Relationship to upstream

- Divergence baseline: upstream `7a14664` (2026-08-31). Since then this fork has
  diverged drastically — the full list is below.
- **Going forward, upstream changes are adopted by cherry-picking** selected commits
  and adapting them. The fork does not track or merge upstream main. As of
  **2026-12-20** every upstream commit from the baseline through upstream
  `v285`-era main (December 2026) is either ported here or listed below under
  *intentionally not carried* — big subsystems have their own port sessions
  scheduled (see the changelog for the batch-by-batch record).
- The upstream README is preserved at [README.original.md](README.original.md).
  Everything not listed below — installation channels (Docker, Homebrew, MacPorts,
  WinGet, release binaries), the full configuration reference, nginx reverse-proxy
  setup, CLI log streaming — works as documented there.
- This fork's changes are tracked in [CHANGELOG.md](CHANGELOG.md) (summary) and
  [DETAILED_CHANGELOG.md](DETAILED_CHANGELOG.md) (long-form, with verification).
- `docker/unified` build assets are kept current with upstream (V100 `sm_70` in
  the CUDA 12 image, two-image CUDA 12/13 layout, untagged-commit vllm-wrapper
  build fix) so future merges stay small, but this fork does not build or publish
  images — use upstream's ghcr.io.

### Intentionally not carried from upstream

- **`cmd/kubeswap`** (Kubernetes backend + Helm chart) — not needed for this
  fork's single-host use.
- **Upstream auth subsystem** (`internal/auth`: auth chain hooks, authFile,
  API-key sign-in UI, grants, session expiry) — this fork keeps the simpler
  Basic/x-api-key gate in `internal/server/auth.go`; porting the full chain
  is scheduled as its own session.
- **Perf-monitor rewrite to pluggable monitors** (`internal/perf` #1382) and
  the **sqlite store refactor** (`internal/store/sqlite` #1122/#1294) — both
  are queued for dedicated sessions; this fork carries its own equivalents
  (sysfs GPU provider, sqlite-backed activity store).
- **`internal/server/usage` package** (pluggable usage-metric extraction,
  #1292) — the architecture stays queued with the sqlite session; the
  per-upstream metric *reading* it would provide (hipfire, FastFlowLM,
  1cat-vllm) is already carried inline in `buildMetrics` (batch 5).
- Upstream's changelog/release automation, `cmd/svg-generator`, `evals/`,
  and the docs-agent fine-tuning pipeline (this fork ships its own docs
  agent UI/backend).

## What this fork changes

### API translation layers

- **Ollama-compatible API** — `POST /api/chat`, `POST /api/generate`,
  `POST /api/embed`, `POST /api/embeddings`, `GET /api/tags`, `POST /api/show`,
  `GET /api/ps`, translated to OpenAI shape and back (streaming and buffered);
  `HEAD /` returns `200` for client reachability probes; model-management endpoints
  return *not implemented*. `passthroughOllama: true` forwards requests unchanged.
- **Anthropic Messages API** — `/v1/messages` translated to OpenAI
  `v1/chat/completions` and responses translated back; `/v1/messages/count_tokens`
  is a raw pass-through. `passthroughAnthropic: true` forwards unchanged.
- **Tailcat** — private end-to-end encrypted serving without a Tailscale
  account: `-listen-tailcat` + the `tailcat:` block (client allow-list,
  exposed model IDs, admin/debug); peers can route through another
  llama-swap with `proxy: tailcat://<connection-token>`; `/api/tailcat`
  status; UI page with the connection token and a shareable peer-config
  snippet; Tailcat-sourced requests show a `tc:` source in activity.

### Web UI (no npm)

- The Svelte/npm UI is replaced by hand-authored vanilla ES-module JavaScript
  committed under `internal/server/ui_dist/` and embedded via `//go:embed`.
  Building requires only Go — no Node.js build step.
- All upstream UI features are ported: activity table, profiles & selectors, model
  detail pages, hardware page, Load Test tab, Help/docs agent, model uptime
  display, loading progress.
- Fork-only UI features:
  - Models page: filter box (id / name / alias / description, peer groups included),
    model descriptions collapsed by default with expand toggle, live uptime for
    ready models, loading percent + message + progress bar while a model starts
  - Capability-aware model pickers: Images/Audio/Speech/Rerank tabs list only models
    that fit the tab, with a "show all" toggle
  - Stats page: split into Active Models (still configured) and Inactive Models
    (usage history for removed/renamed ones)
  - Logs: per-panel "concerns" filter (WARN / ERROR / FATAL / PANIC / 4xx / 5xx),
    ANSI-colored output, regex filter, resizable panes
  - Chat: live per-turn token/speed stats, responsive settings panel with
    `top_k`/`top_p`/`min_p`, collapsible Work section per response, cancelled
    turns keep a "Cancelled" turn with its Retry

### Activity & metrics storage

- **Ported to upstream's store architecture** (upstream #1122/#1294, adapted
  to this fork): `internal/store` is now a contracts package with repository
  interfaces; the concrete backend lives in `internal/store/sqlite` with a
  managed migration chain. Fork extensions carried across: pinned captures
  (now flag-based, in the captures database, and exempt from size pruning),
  the Stats page rollups (per-model totals, averaged speeds, time range),
  and single-row activity Get.
- **Captures persist on disk** (`store.persistCaptures: true`, upstream
  #1294): request/response captures move from a RAM cache to a second
  SQLite file (`<path>_captures`) with size-bounded pruning; pinned captures
  are never pruned. Legacy pins from the pre-port store are imported
  automatically on first startup. Each activity row records its capture's
  ID (`capture_id`), plus `task` (chat/embedding/rerank/speech/... derived
  from the endpoint) and `route`/`peer_id` (upstream #1292's hint plumbing).
- Activity captures with a **Parts view** (per-message token/word/CJK-aware
  estimates) and a split **Chat view for responses** — separate collapsible
  reasoning and content blocks with their own counts, for both streamed and
  buffered chat completions; client-source (IP/forwarded-header) tracking
- Server-side aggregate stats, sortable stats table, estimated cost with per-model
  pricing, INR currency option, compact number display
- oMLX token-per-second usage fields recorded into activity metrics alongside
  tabbyAPI and OpenAI usage shapes

### Hardware & GPU monitoring

- **Pluggable monitor architecture** (upstream #1382): `performance.monitors`
  config lists the monitors to run (`sysmon`, `nvidia-smi`, `rocm-smi`,
  `lactd`, `mactop`, `ioreg`, `d3dkmt`, `sysfs`, `xpu-smi`, `testdata-smi`);
  empty auto-detects by platform. Each monitor accepts `every` and
  `disableIdlePause` overrides plus its own settings. A `Controller` runs the
  monitors, merges readings per device, and keeps an hour of history.
- Intel GPU detection: xpu-smi probing, PCI device-ID tables (Alchemist/Battlemage
  naming), DRM sysfs probing, macOS Metal family/version reporting
- DGX Spark (GB10) detection with a Device row (system vendor/model/family) on the
  Hardware page
- **sysfs GPU monitor** (`internal/perf/monitor/sysfs_linux.go`): reads hwmon and
  DRM fdinfo directly, so hosts without `nvidia-smi`/`rocm-smi`/LACT (Intel `xe`/
  `i915`, and others) still get GPU telemetry in `/metrics` and the UI. Sensor reads
  are throttled and skipped while idle so runtime-suspended cards stay asleep;
  failed reads are retried and last-known values carried so charts don't dip to zero.
- A GPU collector that stops (tool crash, hot unplug) is restarted with a doubling
  backoff (5s→30s, reset once it delivers stats again), so telemetry recovers
  without a llama-swap restart

### Observability

- **Separate log event stream** (`GET /api/events/logs?stream=proxy&stream=upstream`
  — and `http`): a chatty model can no longer backpressure model-status updates on
  `/api/events`; per-model tails at `/logs/stream/{id}` are unchanged
- `logToStdout` copies selected streams (proxy / upstream / http, or `both`) to
  stdout for container log shipping
- **Loading progress from the health check**: an upstream that answers its
  not-yet-ready health check with `{"progress": 0.42, "message": "…"}`
  has that surfaced live — percent, message, and a progress bar in the
  models UI while it starts

### Proxy & configuration features

- **`busyCheck`** (upstream PR #1253): keep a model loaded while its upstream
  reports unfinished work that no open HTTP request represents — a queued
  ComfyUI job, for example. Polls a JSON endpoint once a second and right
  after every proxied request; while busy, swaps queue instead of evicting
  and the TTL holds off; `hold` seconds grace lets clients fetch results.
  Unloading from the API/UI still stops the model; a dead endpoint releases
  it after a few failed polls. Known limitation: the matrix solver's
  preference for sets that keep busy models looks at in-flight requests
  only, not busyCheck — such swaps may wait one extra retry tick.
- **`hooks.on_unload.restore`** — reload a default model after another model
  stops (unload, ttl, eviction, crash), after a quiet period (default 30s),
  and only when that loads without evicting anything, so a model someone
  requested is never displaced (upstream PR #1301)
- **Disabled models** — `disabled: true` takes a model out of rotation:
  requests (including aliases) get 403, it is excluded from `/v1/models`,
  preload and restore, the UI greys it out; `/api` status keeps it visible
  with a `disabled` flag (upstream PR #738, redesigned for this fork)
- **`-print-config`** — print the resolved config (macros expanded, ports
  filled in, secrets redacted) for the whole file or a dotted path such as
  `models.qwen2.5.cmd`; covers `-validate` (upstream PR #1512)
- **Credential stripping on outbound proxying** — `disablePassthroughAuth`
  per model removes client `Authorization`/`x-api-key` before proxying;
  peer forwarding is opt-in via `enablePassthroughAuth` (upstream #1494)
- **Config validation hardening** — self/shadowing aliases, group members
  that are aliases or undefined, negative timeouts, non-string model IDs,
  unknown preload names, duplicate fifo priorities all fail the load; fifo
  priority keys resolve aliases (upstream #1358 #1425 #1447 #1454 #1457
  #1462, PRs #1459 #1461)
- **Config secret redaction** — URL userinfo passwords, `github_pat_`,
  Google `AIza`, AWS `ASIA` key IDs are scrubbed from `-print-config`-style
  output; word-based cmd redaction keeps `--tokenizer-path` readable while
  hiding `--token`-style flags (upstream #1445 #1446, PRs #1465 #1512)
- **Matrix eviction prefers idle models** — the solver keeps sets that
  retain every model still serving a request before minimizing eviction
  cost (upstream #1419)
- `globalConcurrencyLimit` — cap concurrent inference requests across all models
- Automatic capability discovery (`capcompat`): asks the upstream what it supports
  when a model becomes ready, caches it, advertises it via `/v1/models`; a
  `defaultProber` fallback works off plain `/v1/models` JSON for unknown upstreams,
  and llama-server decision models (clef) are detected automatically
- Requests without (or with a wrong) `Content-Type` are tolerated on the model and
  translated (Anthropic/Ollama) routes — the body is normalized before parsing
- Browser-generated headers (`Sec-Fetch-*` and friends) are stripped before
  proxying to peers
- `setParams`/`setParamsByID` keys ending in `?` are set-if-undefined;
  `setParamsByMatch` conditional filters; per-model output-token caps;
  matrix `+auto:orphans` reference (renamed from `+undefined` with the
  upstream #1026 rework)
- Per-model `disableKeepAlives` for upstreams that advertise `Keep-Alive` on
  streamed responses and then close the connection (fixes `proxy error: EOF`
  502s right after a stream)
- ComfyUI models get a `concurrencyLimit` floor of 999 (one open ComfyUI tab
  makes many parallel asset/API requests)
- `POST /models/unload` — llama.cpp-compatible named unload used by Open WebUI
- `/v1/systemone` routed through the POST-JSON model dispatch (decision models)
- `capabilities.voices` override — `GET /v1/audio/voices?model={id}` answered
  from config without starting the model
- Configurable CORS controls; forwarded-header client tracking in activity records

### Reliability & correctness fixes (from upstream)

- `Expect: 100-continue` requests no longer mask upstream error statuses
  (1xx interim responses forwarded, not recorded — upstream #1319)
- Multipart model rewrites keep file part headers; urlencoded rewrites
  re-parse; multipart temp files never leak (upstream #1443 #1438 #1409)
- Preload success judged by process state (a 404 on `/` no longer fails a
  preload — upstream #1389); config reload shuts the old server down before
  preloading the new one (upstream PR #1496); aborted starts honor
  stop/unload timeouts (upstream PR #1475)
- zlib-wrapped `deflate` metric responses decode correctly (upstream PR
  #1463); embedding/rerank requests report a wall-clock prompt rate
  (upstream PR #1231)
- wol-proxy gained `-broadcast` for multi-homed hosts (upstream #1504);
  `make native` builds for the current host (upstream PR #1050)

### Documentation & tooling

- `/api/mcp` — llama-swap's own documentation as MCP tools (used by the Playground's
  Help agent and any MCP client); jq-backed config queries
- Indexed reference docs served to the docs agent
- `wol-proxy` — Wake-on-LAN front proxy with an optional confirmation page and
  wake progress (`-require-confirm`), so monitoring probes don't wake the target
- `make gosec` reports zero findings across linux/darwin/windows; every suppression
  is a reviewed false positive documented in
  [docs/gosec-suppressions.md](docs/gosec-suppressions.md)

## Screenshots

Playground (chat, images, speech, transcription, rerank, load test, help):

![Playground](docs/assets/fork-playground.jpg)

Models page — filter box, descriptions collapsed to the first line, capability
badges, load/unload with live states:

![Models](docs/assets/fork-models.jpg)

Activity log with token metrics and captures:

![Activity](docs/assets/fork-activity.jpg)

Capture viewer — a multi-part request split into separately readable parts
(system, each message, tool definitions) with character, word, and approximate
token counts per part:

![Capture parts view](docs/assets/fork-capture-parts.jpg)

Aggregate usage stats with active/inactive model split:

![Stats](docs/assets/fork-stats.jpg)

Log viewer with per-panel concerns filter:

![Logs](docs/assets/fork-logs.jpg)

Hardware detection on an NVIDIA host:

![Hardware](docs/assets/fork-hardware.jpg)

Hardware detection on an Intel host — Arc Pro B70 detected as Battlemage with
dedicated memory (via xpu-smi + the PCI device-ID table), iGPU via DRM sysfs:

![Hardware — Intel](docs/assets/fork-hardware-intel.jpg)

## Building from source

Requires Go only (the web UI has no build step):

```shell
git clone https://github.com/anantshri/llama-swap.git
cd llama-swap
make clean all
# binary in build/
```

Useful targets: `make test-dev` (go test + staticcheck), `make test-all`
(adds `-race` and long-running concurrency tests), `make gosec` (security scan),
`make native` (build for the current host).

## Configuration

Same as upstream — see [README.original.md](README.original.md) and
[docs/config.example.yaml](docs/config.example.yaml). Minimum config:

```yaml
models:
  model1:
    cmd: llama-server --port ${PORT} --model /path/to/model.gguf
```
