# Changelog

All notable changes to this fork are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Entries track this fork's deltas on top of the upstream base (see the fork
notice in [README.md](README.md); divergence baseline: upstream `7a14664`).
Long-form entries with full context live in
[DETAILED_CHANGELOG.md](DETAILED_CHANGELOG.md).

## [Unreleased]

### Added

- **Fleet hardware view** (issue #31 feedback): per-peer cards show
  CPU/RAM/VRAM/GPU-util sparklines and the disk space of live llama-swap
  peers, plus which models are loaded with their process state. New
  `disk.total`/`disk.free` system metrics feed the disk reading
  (`sys_stats.disk_total_mb`/`disk_free_mb`); the fleet forwards each
  peer's recent performance history (last 40 ticks per series).
- **Fleet tab** (issue #31): a new UI tab aggregating the configured
  peers. The backend (`GET /api/fleet`, operator grant) probes each peer's
  `/api/version` server-side with a short timeout — peer API keys and proxy
  URLs never reach the browser (a failed catalog fetch's error text can
  name the peer's host, same as the existing /api/peers endpoint) and
  classifies peers as live llama-swap,
  reachable upstream, or unreachable, and for live peers fetches their
  stats and hardware snapshots. Rounds are cached a few seconds and run
  concurrently. Cards show status, version, models, tokens and GPUs with
  fleet totals over live peers. Tailcat-transport peers are not probed yet
  (they show as unreachable).
- **Tool & MCP call statistics** (issue #30): metered chat traffic now
  records which tools the client offered (`tools[]`) and which tools the
  model response called (non-streaming and streamed `tool_calls`,
  accumulated per index). The Stats page gains a "Tools & MCP" section —
  ranked tool calls with MCP-server/provider grouping, per-source totals
  and most-called targets (a derived file path when the arguments carry
  one; arguments themselves are never stored). Rows live in the store with
  their own retention via `toolStatsMaxRows` (default 10000), independent
  of `metricsMaxInMemory`. Served by `GET /api/metrics/tools`.
- **Configurable request-body limit + passthrough hangup detection**
  (upstream #1249, #1424): `maxRequestBodyMB` (default 250) replaces the
  hard-coded 250 MB cap on model-dispatched POST bodies, and locally
  dispatched passthrough requests (`/upstream`, `/comfyui`, `/audiocpp`)
  read an HTTP/1.x body up to the limit before waiting on a model swap, so
  a client that hangs up while its model loads no longer gets its request
  forwarded anyway. Larger bodies and HTTP/2 stream as before; peers are
  untouched.
- **Capture deletion** (upstream #1431): `DELETE /api/captures/{id}` removes
  a stored capture (204, idempotent); the Activity table's capture dialog
  gains a Delete button and hides the View button for deleted captures
  until the next refresh. Fork notes: {id} is the
  activity row ID rather than upstream's capture-ID addressing (matching
  the fork UI's convention), and a disabled captures config answers 503
  instead of 404 so clients can tell "not deletable" from "already
  gone".
- **Activity graphs and diagnostics** (upstream #1435): the Activity page
  gains window-based graphs (1h/12h/24h/7d/30d) driven by two new operator
  endpoints — `GET /api/metrics/overview` (request/token buckets, model
  share, hourly output-token heatmap) and `GET /api/metrics/diagnostics`
  (cache/draft/reasoning ratios, request latency, prompt-size speed
  summaries, route/task status groups, per-model cards). Both accept
  repeated `?model=` scoping. The fork renders them with a hand-written
  vanilla-JS/SVG component (upstream uses Svelte); store contracts and the
  SQLite implementations were already in place.
- **Realtime proxying** (upstream #1299/#1310): `GET /v1/realtime` upgrades to
  a websocket and tunnels to the model's server; the connection is tapped
  (read-only) to file one activity row per session — tokens from
  `response.done` usage, session ID, reply count and audio-seconds in
  metadata. Clients name the model via `?model=` or the first
  `session.update` event, with upstream's deferred-model tests ported
  (timeout, ping/close handling, unknown-model error, disconnect cancel).
  The grant-aware `/v1/models` listing now filters
  models, aliases, selectors, pinned names and peer entries by the request's
  model grants, matching upstream's auth semantics.
- **New upstream metric support** (upstream #1369, #1288, #1377): FastFlowLM
  throughput rates (`usage.prefill_speed_tps` / `usage.decoding_speed_tps`,
  fallback), Hipfire explicit rates (`timings.prefill_tok_s` /
  `decode_tok_s`, overriding llama-server timings, overridden by vLLM
  metrics; `latency_ms` raises the duration), and 1Cat-vLLM phase durations
  (`usage.timings.prefill_s` / `decode_s`, filling unknown rates). Automatic
  capability detection (`capcompat`) recognises both servers from their
  `/v1/models` `owned_by`. A shape gate stops the llama-server timings
  reader from clobbering token counts when a foreign timings block appears.
- **Cleaner audio activity records** (upstream #1393): explicitly non-JSON
  responses (`audio/wav`, `text/plain`, images — anything MIME-parseable
  that is not JSON) are recorded with minimal metrics and no invalid-JSON
  warning; a missing Content-Type — or one that fails MIME parsing — keeps
  the parse attempt. (#1399's vLLM prefill-rate fix needs no port here —
  this fork never subtracted queue time from TTFT.)
- **`busyCheck`** (upstream PR #1253): keep a model loaded while its
  upstream reports unfinished work no open HTTP request represents — a
  queued ComfyUI job, for example. A per-model `busyCheck` block polls a
  JSON endpoint (`endpoint` + `fields`) once a second and right after every
  proxied request; while busy a swap queues instead of evicting and the TTL
  holds off; optional `hold` seconds grace after the queue empties lets
  clients fetch results; a dead endpoint releases the model after a few
  failed polls; explicit Unload still stops it. Requests deferred by a busy
  model retry on a one-second scheduler tick.
- **`hooks.on_unload.restore`** (upstream PR #1301): after any model stops
  (unload, ttl, eviction, crash) and no other model has stopped for
  `hooks.on_unload.delay` seconds (default 30), each `restore` model that is
  not running is loaded again, in order — but only if loading it evicts
  nothing, so a model someone requested is never displaced and queued
  requests always go first. A burst of stops debounces into one pass; a pass
  waits at most `healthCheckTimeout` + 30s per model so a silent upstream
  cannot block later restores; unknown names in `restore` fail the config
  load. Built on a new internal no-evict admission path: internal warm-up
  requests are rejected with 409 `ErrWouldEvict` instead of evicting.
  (Adapted: the resume-from-pause trigger is upstream-only — this fork does
  not carry pause/resume #1273.)
- **Disabled models** (upstream PR #738, redesigned for this fork): a
  `disabled: true` model cannot be loaded or requested — starts are refused,
  requests get 403 `model is disabled` (aliases included), management
  unloads return 403, it is excluded from `/v1/models` and the ollama
  listing, preloading and restore skip it with a warning, it never appears
  in the running list, and `modelStatus` reports `state: "disabled"` with a
  `disabled: true` flag so the UI greys it out and hides the Load/Unload
  button. Useful for switching a model off without deleting its config.
- **`-print-config` flag** (upstream PR #1512): prints the resolved config —
  macros expanded, `${PORT}` filled in, credentials redacted — then exits.
  Takes `.` for everything or a dotted path for one part
  (`models.qwen2.5.cmd` works even though the ID contains a dot). Loading
  runs the same checks as `-validate`, so it covers validation too; macro
  declarations are omitted so a credential in an innocently named macro is
  never printed. (Adapted: the upstream auth-hooks pre-check is not carried
  — this fork does not include the upstream auth subsystem.)
- **Credential stripping on outbound proxying** (upstream #1494): new
  `models.*.disablePassthroughAuth` removes the client's `Authorization` and
  `x-api-key` headers before a request reaches the upstream (off by default,
  so the local-model default is unchanged), and new
  `peers.*.enablePassthroughAuth` controls whether a client's credentials are
  forwarded to a peer — peer forwarding is now opt-in, which is a deliberate
  default change: peer requests no longer carry the client's key unless
  configured.
- **wol-proxy `-broadcast`, `make native`**: wol-proxy gains `-broadcast`
  to target a directed broadcast address on multi-homed hosts (upstream
  #1504); `make native` builds for the current host (upstream PR #1050).
  (The `hooks.on_unload.restore`, busyCheck, Open WebUI unload and disabled
  models features listed here as queued have since landed — see the batch-3
  and batch-4 Added entries.)
- **Preload ordering on config reload** (upstream PR #1496): a config reload
  now shuts the old server down (and closes a replaced store) *before*
  preloading on the replacement, so old upstream processes release their
  ports and GPUs first (#1495). Preload runs once per server, is skipped
  after shutdown begins, and Shutdown waits for an in-flight preload to
  finish.
- **Stop/unload timeouts honored when aborting a start** (upstream PR
  #1475): tearing down a child after a failed start uses the caller's stop
  timeout (bounded below by the larger of `unloadTimeout` and a 5s default)
  instead of a hardcoded 5s grace, so short timeouts escalate promptly and
  long graceful exits complete.
- **Config secret redaction hardening** (upstream PR #1512): `RedactedYAML`
  redacts *before* path selection, so `-print-config models.m1.env` still
  hides secrets; paths may address keys containing dots (`models.qwen2.5`);
  model IDs that merely look like credential words (`tokenizer`) are no
  longer blanked; cmd/cmdStop redaction became word-based (shlex-style
  parsing) so `--tokenizer-path` stays readable while `--token`,
  `--api-key`, `HF_TOKEN=…` and `AUTHORIZATION=Bearer …` are hidden; the
  `auth` word now flags env entries too.
- **oMLX upstream guide and config example**: new KB article
  `guides/upstreams/omlx` explaining why the stock `mlx-lm server` leaves
  Activity prompt/generation speeds unknown (usage carries token counts only,
  and streaming usage needs `stream_options.include_usage`) and how oMLX
  fixes it by reporting `prompt_tokens_per_second` /
  `generation_tokens_per_second`; the config example gains an oMLX model
  entry with one process serving a whole `--model-dir` via `aliases`.
- **Video generation API** (`/v1/videos`, upstream PR #991, unmerged
  upstream): async job creation (`POST /v1/videos`), blocking generation
  (`POST /v1/videos/sync`), job status (`GET /v1/videos/{id}`), content
  download (`GET /v1/videos/{id}/content`), and deletion
  (`DELETE /v1/videos/{id}`) — the GET/DELETE routes dispatch by the
  required `?model=` query parameter (DELETE joins GET in the
  query-model convention), and profile/selector rewrites keep the query
  model in sync. New `video` capability mappings
  (`video_generation`, `image_to_video`, `video_to_video`,
  `video_understanding`) feed `/v1/models` and the pickers; a vLLM-omni
  example model is in the config example. The Playground gains a **Video**
  tab (async jobs with live status polling, sync mode, reference image,
  size/seconds/fps/negative prompt plus an advanced-JSON field for
  backend-specific parameters, in-browser playback and job deletion).
- **Activity stats fix** (upstream PR #1147, unmerged upstream): a
  model-filtered stats query over-counted — `TotalRequests` used the
  global `MAX(id)`, which counts interleaved rows from other models.
  Filtered queries now count their own rows; the unfiltered all-time
  total still uses `MAX(id)` so it survives pruning.
- **Tailcat subsystem** (upstream #1074/#1098/#1166/#1169/#1183, previously
  the intentionally-skipped set): private, end-to-end encrypted access
  without a Tailscale account or control plane.
  - Serve over Tailcat's virtual TCP port 80 with
    `-listen-tailcat <server.private.json>`; the `tailcat:` config block
    gates which clients (`allow`, deny-by-default node keys or `*`) and
    which public model IDs (`models`) are reachable; `admin: true` unlocks
    the normal surface, `debug` adds transport logs. All policy updates on
    config reload without restarting the listener.
  - Peers can route through another llama-swap via
    `proxy: tailcat://<connection-token>` (+ optional persistent
    `tailcatKey`); tailcat peers default to a 300s response-header timeout
    for remote cold starts.
  - `/api/tailcat` reports listener status; activity records carry
    Tailcat's authenticated source (`tc:` prefix), and the activity API
    gains a literal `src_prefix` filter (wildcard-safe bounded-range
    match, new src index).
  - New Tailcat page in the UI: masked/revealable connection token, a
    copy-paste `peers` config snippet for sharing, and a Tailcat-sourced
    activity table.
  - Fork adaptations: `internal/server/tailcat.go` extracted (upstream
    keeps the handlers in server.go), `peer.go` + `peer_test.go` taken
    wholesale (no fork-specific content), store `SrcPrefix` filter +
    index ported onto this fork's store API, gosec hardening on the
    imported code (explicit error handling + one ledgered G304 marker for
    the operator-supplied key path), `redactString` scrubs `tailcat://`
    proxies, config-schema/example/KB guide added. Live-listener E2E was
    not possible in this container (needs the `tailcat` CLI / relay
    network); coverage is the upstream in-memory transport tests, server
    policy tests, config validation tests, and store filter tests.
- Capture dialog sections remember their collapse state: switching the
  response Chat/Pretty/Raw tabs (or copying, or the parts collapse/expand
  controls) re-renders the whole dialog, but a manually collapsed Request
  Headers/Body or Response Headers section now stays collapsed; a fresh
  capture opens everything again.
- Activity capture viewer: buffered (non-streaming) chat-completion
  responses now get the same split view streamed responses have — a
  **Chat** tab with separate collapsible `reasoning` and `content` blocks
  in the request parts-view style (role chip, field label, char/word/≈token
  counts; reasoning keeps its tinted style and the block collapses, so long
  reasoning no longer buries the answer in pretty-JSON). Chat-shaped JSON
  responses land on the Chat tab by default; embeddings/errors and other
  JSON keep Pretty/Raw. Copy on the Chat tab concatenates reasoning +
  content as before.
- Docs: new KB guide `guides/api-integration/opik` — running Opik (open-source
  LLM observability/evaluation) against llama-swap's OpenAI-compatible `/v1`
  endpoint: the AI Providers "vLLM / Custom provider" setup for the Playground
  and Online Evaluation (including the Docker host networking gotcha), and the
  Python SDK LLM-as-judge configuration via `OPENAI_BASE_URL` + the LiteLLM
  `openai/` model prefix.
- Models dashboard: model descriptions now start collapsed to their first
  line with an expandable chevron (expanded state survives the frequent SSE
  re-renders), and a filter box matches model id, name, alias, and
  description text — including peer models; a matching peer group name shows
  the whole group. While filtering, the Profiles/Selectors cards yield the
  screen to the matches and a no-match empty state names the query. The
  models table uses a fixed layout so the Load/Unload and State columns stay
  on screen beside long descriptions, and long URLs wrap instead of forcing
  a horizontal scrollbar.
- Playground model pickers on capability-bound tabs (Images, Audio, Speech,
  Rerank) now list only models that fit the tab by default — a
  text-generation model no longer clutters the Images tab. A footer toggle
  shows the full list (with the hidden count) and flips back; tabs without a
  capability constraint (Chat, Docs) are unchanged.
- Stats page: usage is now split into two tables — **Active Models** (still
  present in the running configuration, matched via `/v1/models` plus the
  live SSE store including aliases) and **Inactive Models** (usage history
  for models removed or renamed since). Both share sort state; a model
  removed mid-session moves to Inactive without a reload.
- Logs page: each log panel gained a persistent "concerns" filter (warning
  triangle button) that keeps only lines worth escalating — `[WARN]`/
  `[ERROR]`/`[FATAL]`/`[PANIC]` level tokens, severity words in upstream
  output (warn/error/fatal/panic/crash/critical/failed/exception/traceback/
  SIGSEGV/SIGABRT/SIGTERM), and 4xx/5xx access-log statuses. Composes with
  the existing regex filter.
- Activity captures: the capture dialog's Request Body gained a **Parts** view
  that splits a JSON request into separately readable pieces — top-level
  `system`/`instructions`, every `messages[]` entry by role (including bare
  Responses-API `function_call` / `function_call_output` input items), each
  tool call and tool result, and the tool definitions — with per-part
  character, word and approximate token counts (≈1 token per CJK character,
  other text chars ÷ 4; the proxy ships no tokenizer, so the number is
  labelled an estimate). Multi-part requests open on the parts view;
  single-part bodies keep the pretty JSON view. `Collapse all` / `Expand all`
  controls sit next to Copy for long contexts, and tool results, tool-call
  inputs and function outputs that carry JSON are rendered pretty-printed.
- Port of upstream PR #1075: a `setParams`/`setParamsByID` key ending in `?`
  (e.g. `max_tokens?: 4096`) is set-if-undefined — the value applies only when
  the request does not already carry that parameter, so configs can supply
  defaults without clobbering clients. Works on model and peer filters;
  stripped parameters count as undefined and a hard spelling of the same key
  wins over the `?` form. Backward compatible (fixes upstream #1052).
- Global concurrency limit: a top-level `globalConcurrencyLimit` caps
  inference requests served at once across all models combined, independent
  of per-model limits. Default 0 (no limit); once the cap is reached requests
  are rejected with HTTP 429 rather than queued. Implemented as middleware at
  the top of the inference chain, only wired when the limit is > 0
  (upstream #1086/#1110, commit `41ec321`).
- Docs Agent `get_config` tool now answers jq queries instead of a dotted
  path: the agent can request exactly the slice of the running configuration
  it needs (`.models | keys`, `.models.qwen3`, …) instead of paging through a
  full dump. Evaluation is bounded by a 5s timeout, a value-count cap, a
  32 KB result cap, and a heap-growth guard, since `/api/mcp` needs no
  credentials by default and jq is a real language. The Help agent's system
  prompt documents the query form (upstream #1087/#1085, commit `a77f107`).
- Automatic capability discovery (new `internal/capcompat`): when a model
  becomes ready, llama-swap asks the upstream what it supports — context
  length, input/output modalities, tools — and caches the result in the
  sqlite store (new `cache` table), so an unloaded model still advertises its
  real capabilities in `/v1/models`. Configured `capabilities` always win
  field-by-field; `capabilities.disableAuto: true` opts a model out.
  Probes support llama-server, vLLM, and halogen (Strix Halo) upstreams. The
  activity store gains a general-purpose key/value cache API (upstream
  #1083/#1105, commit `eeac3e6`).
- Approximate token-cost estimates on the Stats page. A new top-level
  `pricing:` config section sets the display currency (USD, or INR with a
  configurable `usdToINR` rate, default 95) and default per-million-token
  rates; a per-model `pricing:` block overrides them. The server publishes the
  snapshot through `GET /api/metrics/pricing` and embeds it in
  `/api/metrics/stats`; the Stats page shows an "Est. Cost" summary tile and a
  sortable per-model column. Cached tokens are deducted from billable input
  and charged at their own rate (the input rate when unset). The UI's Settings
   page adds per-browser overrides (cost on/off, currency, INR rate, default
   rates) plus a "Compact large numbers" toggle that compresses Stats-page
   token/request counts to M/B/T suffixes with exact values on hover.

### Added

- **Inference locking / pause-resume** (upstream #1521, #1273): pause all
  inference or individual models via `POST /api/models/pause[/model]` and
  resume via `POST /api/models/resume[/model]`; locks persist in the store's
  key-value table across restarts and reloads. Locked models refuse
  dispatch and upstream passthrough with 503, the start gate refuses swaps,
  preloading and restore skip locked models, and the pause state streams to
  the UI via a `pauseChanged` SSE event.
- **Peer model catalogs** (upstream #1363): peers fetch their model list
  (`peers.*.catalog`: path, refresh seconds, limit, transitive toggle) so
  `add <regex>`/`remove <regex>` rules can discover models beyond literal
  IDs. A peer with no models list discovers everything it serves; peers
  with only literal models still fetch the catalog to attach metadata to
  their models. Catalogs persist in the store's key-value table, refresh
  on a loop and on demand (`POST /api/peers/{peer}/refresh`), and their
  models appear in `/v1/models` with the peer's own name, description,
  context length and capabilities carried through (`meta.llamaswap.type:
  peer`). New `/api/peers` endpoint reports per-peer model counts and
  discovery state.
- **Pluggable performance monitors** (upstream #1382): `performance.monitors`
  config lists the monitors to run (sysmon, nvidia-smi, rocm-smi, lactd,
  mactop, ioreg, d3dkmt, sysfs, xpu-smi; empty auto-detects by platform),
  each with per-monitor `every`/`disableIdlePause` overrides and settings;
  a Controller runs them, merges readings per device, and keeps an hour of
  history. The fork's sysfs GPU monitor lives on as
  `perf/monitor/sysfs_linux.go`; `/api/performance` and `/metrics` keep
  serving the fork's existing response shapes so the vanilla UI is
  unchanged.
- **Auth hooks, grants and UI sign-in sessions** (upstream #1420, #1428,
  #1429, #1449, #1453, #1492, #1497, #1506, #1510): the fork's `apiKeys`
  gate is replaced by upstream's auth-hook chain — `auth:` blocks compose
  authFile (with hashed `sha256:` keys), apiKeys, anonymous and allow hooks;
  `grants:` blocks add model/inference/operator/upstream/skipCapture/
  allowHeaderFlag grants by source IP, key name, header, tailcat node or
  `when:` expressions. The web UI signs in with an API key over a
  cookie-based browser session (`ui.session`: ttl, maxLifetime, secret —
  TTL default 168h, max lifetime 720h, secret ≥ 32 chars), with sign-out,
  renewal-on-activity, and sign-in rate limiting. Route access is
  grant-based: inference endpoints need `inference` + a matching `model`
  grant, the UI API needs `operator`, upstream passthroughs need
  `upstream` + `model`. `apiKeys:` keeps working unchanged (converted to a
  single apiKeys hook granting full access); `-validate` now builds the
  auth hooks too. The fork's vanilla UI gains a sign-in gate page.

### Changed

- **Usage parsing ported to upstream's `internal/server/usage` package**
  (upstream #1292 final state, completing batch 5): token/usage extraction
  moved out of `metrics.go` into 15 upstream-specific extractors
  (llama-server, vLLM, TabbyAPI, oMLX, kyojin, radiance, halogen, hipfire,
  FastFlowLM, tensorfold, gufo, crucible, Anthropic, OpenAI, auto), each
  with upstream's own 295-test suite and fixtures. The extractor is picked
  from the request's detected upstream: local models via capcompat
  detection (new `capcompat.Service.Upstream`), peers via their proxy host
  (`hint.ForURL`); unknown upstreams use the auto extractor that reads
  every format. The fork's wall-clock prompt-rate fallback for
  zero-output/embedding requests (upstream PR #1231, unmerged) is preserved
  as a post-extract step, as is the quiet handling of non-JSON responses.
  The inline `parseMetrics`/`buildMetrics`/`processStreamingResponse`
  parser (~300 lines) and its test suite were removed — superseded by the
  package's own tests.

- **Store ported to upstream's repository architecture** (upstream #1122,
  #1294, #1486, #1292-hint, adapted): `internal/store` is now the contracts
  package (`Store` interface, `ActivityRepository`, `CaptureRepository`,
  `KeyValueRepository`, `CacheRepository`); the concrete backend lives in
  `internal/store/sqlite` with its own migration chain, a read/write
  connection-pool split (#1486: activity reads no longer stall writes), and
  a separate captures database. Fork adaptations: the Stats-page rollups
  (per-model totals/averages/time range) and single-row `Get` are carried as
  repository extensions; pinned captures survive as flag-based pins in the
  captures database (never pruned, instead of copied blobs); a startup
  migration imports the legacy `pinned_captures` blobs; the migration chain
  upgrades pre-port databases in place (new columns task/route/peer_id/
  reasoning_tokens/capture_id/draft_rounds/prompt_ms/decode_ms/queue_ms/
  cache_restore_ms, key_values table, pins table).
- **Captures persist on disk**: new `store.persistCaptures` config keeps
  request/response captures in `<path>_captures` (size-bounded pruning via
  `captureBuffer`); every activity row records its capture ID. Without the
  flag, captures stay memory-only as before. The in-memory capture cache
  tier was removed — the store is the single capture home.
- **Activity rows carry task/route/peer** (upstream #1292's hint plumbing):
  new `internal/hint` package; the metrics middleware tags each row with the
  inference task derived from the endpoint (chat, embedding, rerank,
  speech, video, ...) and the dispatch layer records local-vs-peer and the
  serving peer ID.

### Fixed
- **Fleet `gpu_stats` lost its history**: the legacy performance
  serializer kept one snapshot per GPU, overwriting it on every tick,
  so `gpu_stats` carried only latest-tick values. The fleet sparklines
  (VRAM/GPU util) and the Performance page's GPU charts — which render
  `gpu_stats` as a time series — could never draw a line against a
  real backend. Snapshots are now keyed per GPU per tick (time order,
  stable device order within a tick), with a serializer regression
  test.
- **Fleet GPU TEMP graph**: the first hardware graph on a peer card is
  now the GPU temperature (averaged across GPUs that report it; a
  `temp_c` of 0 counts as unreported), rendered full-width on a 0–100°C
  scale with the current reading as its label.
- **Activity window switcher was inert**: the 1H–30D buttons called
  `store.update()` with a string, but `update()` takes a function — the
  click threw a TypeError and the window never changed. Uses `set()`
  now, with a selftest that clicks through to `window=30d`.
- **Activity chart labels clipped and colliding**: the overview
  timeline/heatmap SVGs reused the token-histogram label class
  (26px in viewBox units), clipping y-axis tick labels off the viewBox
  edge and stacking the "0" tick, the corner time label, and the first
  bucket label on top of each other; the weekday×hour heatmap scaled to
  ~2x on wide screens with day names cut off. Charts now use a
  right-sized tick class, skip corner-colliding labels, and cap the
  heatmap width.
- **Fleet spark grid misaligned**: the CPU/RAM/VRAM/GPU spark cards
  wrapped unevenly depending on card width (e.g. 3+1 with an orphan
  GPU card). They now sit in a fixed 2×2 grid, and peers without
  hardware graphs no longer stretch to match the tall live-peer cards.
- **Activity table failed to render rows** (Capture column): `cellHtml`
  referenced the per-instance `deletedCaptureIds` set from module scope,
  so every row render threw `ReferenceError` and the table stayed empty.
  The set is now passed to `cellHtml` as a parameter, and the UI
  selftest suite mounts `ActivityTable` against mocked activity data so
  row rendering (previously skipped when the table was empty) is
  covered.
- **BusyCheckHold test race fixed** (Windows CI): the test waited on
  Busy(), which is true while a busy-check probe is merely pending — it
  now waits until the poller actually observed the busy queue, and the
  hold assertions observe windows instead of single instants.
- **Windows CI fixed**: the auth-file concurrent-reload test retries
  rename-over-open-file (Windows denies what POSIX allows), and the
  Windows config test resets the derived peer-model index before
  comparing.
- **Flaky streamed tool-call test fixed** (Windows CI): streamed calls
  are now emitted in `CallIndex` order instead of Go map order, making
  extraction deterministic.

- **UI selftests in CI** (Playwright): a new `ui-selftest.yml` workflow
  builds the binary, starts it with a test config, and runs the embedded
  `__selftest.html` browser suite plus a blank-page check (the SPA entry
  must mount with no console errors and no failed subresource requests)
  via `scripts/ci/ui-selftest.py`. Locally: `make ui-selftest`.
- **Blank web UI fixed** (bad ES-module import): `js/signinGate.js` imported
  `../uiAuth.js`, resolving to `/ui/uiAuth.js` (404) instead of
  `./uiAuth.js`; one failed import unloads the whole module graph, so
  `main.js` never ran and the page rendered empty. A new Go test
  (`TestServer_UIModuleImportsResolve`) walks every embedded module and
  fails CI on any relative import that does not resolve, so this class of
  breakage cannot ship again.
### Fixed

- **swaputil rewrite fixes** (upstream #1443, #1438, #1409): multipart model
  rewrites keep the file part's original headers (a client `Content-Type`
  like `image/png` is no longer replaced with `application/octet-stream`);
  urlencoded model rewrites clear the parsed form fields so later handlers
  read the model from the rewritten body; `extractContext` removes multipart
  temp files on every path, including failed parses.
- **Filter middleware skips body-less requests** (upstream #1354): JSON and
  multipart filters only engage on POSTs that are not websocket upgrades, so
  `GET`-style upstream routes pass through untouched (#1352).
- **1xx interim responses forwarded, not recorded** (upstream #1319): with
  `Expect: 100-continue` requests the recorders no longer mistake the 100
  Continue for the final status, so upstream 4xx/5xx reach clients with the
  right code and the access log records the real one (#1316).
- **Preload success judged by process state** (upstream #1389): a model whose
  upstream answers `/` with 404 (llama-server without web UI, kokoro-fastapi)
  now counts as preloaded once its process is ready, instead of logging a
  failure.
- **Matrix eviction prefers idle models** (upstream #1419): matrix and FIFO
  eviction planning receives per-model in-flight request counts; among
  feasible sets the solver keeps one that retains every model serving a
  request before minimizing eviction cost, so FIFO retries queued requests
  as models become idle.
- **Prompt-rate wall-clock fallback** (upstream PR #1231): embedding and
  rerank requests (zero output tokens, no backend rates) report a prefill
  speed from the wall-clock duration instead of "unknown" in Activity.
- **deflate metrics decoding accepts zlib wrappers** (upstream PR #1463):
  HTTP `deflate` responses that use a zlib container (and raw streams whose
  first bytes merely look like one) are decoded correctly, fixing metrics
  collection against servers that follow RFC 9110 §8.4.1.2 loosely.
- **Valid listen URL in the startup log** (upstream #1444): the default
  `:8080` listen prints as `http://localhost:8080` instead of the invalid
  `http://:8080`.
- **Config validation hardening** (upstream #1358, #1425, #1447, #1454,
  #1457, #1462; upstream PRs #1459, #1461): the loader now rejects a model
  alias equal to its own ID, an alias that shadows another model's ID, a
  group member that is an alias or not a defined model, a negative
  `timeouts.connect`/`timeouts.tlsHandshake` (model or peer), a non-string
  model ID (unquoted numeric/boolean keys like `007:`), and an unknown name
  in `hooks.on_startup.preload`. `routing.scheduler.settings.fifo.priority`
  now resolves alias keys to model IDs (the scheduler looks IDs up) and
  rejects a model listed twice by ID and alias.
- **Config secret redaction** (upstream #1445, #1446; upstream PR #1465):
  `RedactedYAML`/`-print-*` output now scrubs passwords in URL userinfo
  (`http://user:pass@host`), GitHub fine-grained tokens (`github_pat_…`),
  Google API keys (`AIza…`), and AWS temporary key IDs (`ASIA…`); token
  scrubbing merges overlapping matches so a credential containing another
  token format (an `sk-` run inside a Google key) is redacted whole.
- Playground → Images: opening the SDAPI **Settings** panel no longer throws
  `ReferenceError: escapeHtml is not defined` and render nothing. The panel's
  negative-prompt textarea escaped through `escapeHtml()` without importing it
  from `js/dom.js`, so the settings grid stayed empty and the LoRA controls
  were unreachable until the page was reloaded. The import is now present
  (`js/components/imageInterface.js`).
- perf sysfs GPU provider (Linux): GPU/VRAM temperature, fan and power
  charts no longer saw-tooth to zero while a model is busy. On cards that
  runtime-suspend between generation bursts (observed on Intel Arc B70 /
  xe) an hwmon pass can fail entirely while the device wakes up, and the
  poller published the zeroed sample as-is — the live feed alternated
  `temp 70 / 0 / 70 / 0` mid-generation. Failed passes are now retried once
  after 100ms (the first read kick-starts the resume), last-known values
  are carried forward for up to 30s (power only while the card is busy),
  and the throttle clock advances only on successful passes so failures
  are retried next tick.
- perf sysfs GPU provider (Linux): fdinfo records without `drm-pdev`
  (kernels before ~6.8) were counted on every discovered GPU — on multi-GPU
  hosts this inflated VRAM/utilisation and marked idle cards active (which
  then woke them for hwmon reads). Records are now attributed through the
  render node's sysfs device link, and unattributable records are skipped
  when more than one GPU is present. Duplicated or fork-inherited DRM fds
  sharing one `drm-client-id` no longer double-count VRAM. Test suite moved
  to the repo's `TestSysfs_<case>` naming convention.
- hw Intel detection: an xpu-smi detail response with an empty BDF no longer
  discards the device before the listing's BDF fallback can apply;
  integrated GPUs no longer publish borrowed system RAM as memory capacity;
  a generic `Intel(R) Graphics [0x…]` device name is replaced by the mapped
  marketing name from the PCI table (e.g. Arc Pro B60); Battlemage table
  gains device ID `0xE215`; the absent-tool test no longer depends on the
  host's installed binaries.

### Added (selective upstream-PR ports)

- Surface the upstream's own log output in the error when a model process exits
  before becoming ready, instead of the opaque "upstream command exited
  prematurely" (upstream PR #897).
- `POST /models/unload` — llama.cpp-compatible named-model unload used by
  Open WebUI (upstream PR #924).
- `setParamsByMatch` request filter: set parameters when a request field
  matches a configured value, plus map/list macros usable as whole values
  (upstream PR #934).
- Per-model output-token caps (`capabilities.max_output_tokens`) enforced after
  user filters, and dynamic reasoning-effort selection for llama.cpp b8605+
  (`capabilities.reasoning` with per-effort budgets); both surfaced as
  `/v1/models` metadata extensions (upstream PR #915). The capability probe is
  bounded by a 2s timeout so an unresponsive upstream cannot stall startup.
- Matrix `+undefined` reference: a set can include every model not named by
  any other set expression (upstream PR #1026).
- Proxy forwarded headers: activity records now carry the client source —
  `xff:`-prefixed when taken from `X-Forwarded-For`/`X-Real-IP`, otherwise
  `ip:` + connection address — persisted as `ActivityLogEntry.Src` via a new
  sqlite migration and accepted as an activity sort key (upstream #1130,
  commit `2edad4a`).
- Request totals survive activity pruning: stats `TotalRequests` uses
  `MAX(id)` instead of `COUNT(*)` so the all-time total stays stable
  (upstream #1136, commit `96e6f94`).
- A model's TTL idle window now starts when the process becomes ready, so a
  positive-TTL model gets its full idle window even before the first request
  (upstream #1095, commit `21bc145`).
- The zstd encoder pool is replaced by a single bounded shared encoder,
  cutting retained memory from ~20 MiB per core to one bounded instance
  (upstream #1123, commit `0e1f797`).
- tabbyAPI `usage` extensions (`prompt_tokens_per_sec`,
  `completion_tokens_per_sec`, `total_time`) are extracted into activity
  metrics (upstream #1104, commit `8fa8589`).
- Configurable CORS controls (upstream #1133, commits `769dbac` + follow-up):
  a new `security.cors` config block — `allowedOrigins`, `allowCredentials`,
  `allowPrivateNetwork`, `allowedMethods`, `allowedHeaders`,
  `exposedHeaders`, `maxAge`. Omitting `allowedOrigins` keeps the permissive
  any-origin default; setting it switches to deny-by-default. CORS headers
  are only sent when the request carries an `Origin`, and upstream-set CORS
  headers are stripped from proxied responses so exactly one set reaches the
  client. Replaces the old hardcoded permissive middleware; the redundant
  `/api/tags` Origin echo was removed (it would have bypassed the
  restriction).
- Clean upstream cherry-pick batch (no hand merges required):
  - ComfyUI models' `concurrencyLimit` floor raised from 50 to 999 — one
    open ComfyUI tab makes many parallel asset and API requests, so the old
    floor was still throttling it (upstream #1189, commit `7e18554`).
  - `/v1/systemone` is routed through the POST-JSON model dispatch
    (upstream #1197, commit `45b78e2`).
  - Capability discovery gained a `defaultProber` fallback that works off
    plain `/v1/models` JSON, replacing the vllm-specific prober in the
    chain so unknown upstreams still get context length and text in/out
    capabilities detected (upstream #1198, commit `9db37d0`).
  - oMLX usage fields (`prompt_tokens_per_second`,
    `generation_tokens_per_second`) are extracted into activity metrics
    (upstream #1199, commit `783c323`).
  - Per-model `disableKeepAlives` option: llama-server advertises
    `Keep-Alive` on streamed responses and then closes the connection, so a
    POST right after a stream could hit `proxy error: EOF` (502) on the
    pooled connection; the option disables upstream connection pooling for
    models that need it (upstream #1205, commit `d60d084`).
  - wol-proxy: `-require-confirm` flag with a confirmation page and wake
    progress tracking, so monitoring probes don't restart the target server
    (upstream #1213, commit `8db9566`).
  - docker/unified audio.cpp: download and mp3 support (upstream #1157,
    commit `aa8031f`); static eSpeak-ng build with phoneme data installed
    (upstream #1182, commit `a6f3b09`).
- Upstream picks whose only conflicts were the deleted Svelte UI — resolved
  by dropping `ui/src` and porting the user-visible half to the vanilla UI:
  - DGX Spark (GB10) hardware detection (upstream #1163, commit `ccccb20`),
    with the Svelte Hardware-page changes ported to the vanilla page: a
    Device row (`system.vendor/model/family` — e.g. "NVIDIA DGX Spark
    (GB10)") in the System card and text summary, and Power now falls back
    to `nominal_power_watts` ("W (nominal SoC)") when no power limit is
    reported.
  - Model uptime tracking: `modelStatus` entries carry `readySince` (RFC
    3339) and `uptimeMs`; the models table's State cell shows a
    live-ticking uptime (updated in place once a second, computed from the
    server-provided `uptimeMs` so browser clock skew cannot skew it, and
    anchored per uptime value so unrelated re-renders never reset the
    displayed age) and the model detail Details tab shows uptime +
    ready-since. The playground marks interrupted turns — aborted turns
    keep a "Cancelled" turn with its Retry, failed turns mark their error
    and retry (upstream #1173, commit `85a109b`; sidebar resize and
    middle-truncated IDs are Svelte-shell specifics with no vanilla
    equivalent, and the docs-agent variant was left as-is).
  - `/audiocpp/` passthrough endpoint serving audio.cpp's own web UI via the
    reserved `audiocpp_auto` model, with the open-model link on the models
    table targeting it (upstream #1223, commit `fd49827`; G710 suppression
    carried over from comfyui.go — same fixed-prefix same-origin redirect).
- perf: a GPU collector that stops (e.g. nvidia-smi crashing or being
  absent while the monitor runs) is restarted with a doubling backoff
  (5s→30s, reset after a collector delivers stats), and nvidia-smi exits are
  logged instead of silently discarded (upstream #1196, commit `5dd7f88`;
  their error-logging `cmd.Wait()` variant kept over our gosec-motivated
  discard — it checks the error, so the zero-gosec bar holds). Two test
  fixes on top: the fake restart-wait is paced by 1ms — with an instant
  wait the restart loop cycled faster than the test could drain and the
  drop-on-full publish lost the exact stat a test awaited (an upstream test
  race that surfaced here under parallel-suite timing) — and the new tests'
  wait deadlines carry load headroom.
- Hand-merge batch 5 (upstream catch-up):
  - `models.capabilities.voices` override: set a voice list in the config
    and `GET /v1/audio/voices?model={id}` is answered from it — the model
    is not started and the upstream is not contacted. The speech tab's
    dropdown drops its `(refresh)` pseudo-entry (a dedicated refresh button
    already existed) (upstream #1225, commit `163fd1d`).
  - go.mod carries upstream's temporary gopsutil replace
    (`hsdfat/gopsutil v4.26.9-0.20260925…`) for the gopsutil panic fix —
    hand-applied without the tailcat dependency their commit carried
    (upstream #1180, commit `a2bf16e`).
- Hand-merge batch 4:
  - Loading progress from the health check (upstream #1212, commit
    `d3ab665`): an upstream that answers its not-yet-ready health check
    with `{"progress": 0.42, "message": "…"}` has that reported live —
    `modelStatus` SSE entries carry `loadingProgress`/`loadingMessage`
    (each tick re-sends the status, so no client polling), and the vanilla
    models table shows the percent next to the starting state, the
    truncated message, and a thin progress bar in the State cell; the
    model detail header shows percent + message. Kept deliberately simple:
    two helpers in `util/modelUtils.js` and five CSS rules, no new
    components or stores. Documented for upstream authors in the
    writing-cmd KB guide.
- Hand-merge batch 3:
  - Logging rework (upstream #1172, commit `bbdb55d`): log data moves off
    `/api/events` onto its own `GET /api/events/logs?stream=proxy&stream=…`
    SSE endpoint, so a chatty model can no longer backpressure model-status
    updates. `Server` carries a single `logmon.Group` (proxy/upstream/http
    streams) instead of three monitors; `logToStdout` copies selected
    streams to stdout; per-stream and per-model `/logs/stream/{id}` tails
    are unchanged. The vanilla UI opens a second EventSource for the log
    stream with the same envelope — logs page behavior is identical.
    Restores the three `APILogEvents` tests trimmed during the #1215 port
    (they arrived with this commit, as predicted), plus a fix for an
    upstream race in the no-history test: monitor delivery is asynchronous
    (Write → channel → publish goroutine), so a pre-subscription write
    could arrive as a live event; the test now probe-drains the broadcast
    before subscribing.
- Hand-merge batch 2:
  - docker/unified: vllm-wrapper builds correctly on untagged commits via the
    new shared `lib-release.sh` revision resolver (upstream #1156, commit
    `e054c90`; the kubeswap stage from the upstream diff dropped — no
    kubeswap here). sm_70 (V100) compiled into the CUDA 12 image, with
    upstream's reworked `build-image.sh` adopted wholesale — two-image CUDA
    12/13 layout with per-platform arch tables (upstream #1187, commit
    `0ac43bb`, user-approved supersede; README GPU-support section updated
    to match).
  - Matrix orphan reference renamed and reworked onto upstream's evolution
    of the same #1026 feature: `+undefined` becomes **`+auto:orphans`**,
    with a shared `buildModelSet` root, `SynthesizedOrphans()` accessor and
    richer startup logging (upstream commit `bea6428`). **Breaking** for
    configs using `+undefined` — rename the reference; the semantics are
    unchanged. Our two legacy `*_undefined_test.go` files were superseded
    by upstream's `*_orphans_test.go` (same coverage plus YAML and
    reference-validation cases).
  - semgrep: whole-repo scan now reports zero findings — the #1213
    wol-proxy confirm/loading pages and the capcompat test fixtures carry
    inline `nosemgrep` markers with reasons; `docs/semgrep-suppressions.md`
    updated with the new sites and the `django-no-csrf-token` misfire
    category.
- Hand-merge batch 1 (one small manual resolution each):
  - Requests without (or with a wrong) `Content-Type` to the model POST-JSON
    routes are tolerated — the body is normalized before the model lookup and
    filters parse it (upstream #1194, commit `486376e`; extended to the
    Anthropic/Ollama translated chains so the same sloppy clients translate
    too — covered by a no-content-type `/v1/messages` test).
  - Browser-generated headers (`Sec-Fetch-*` and friends) are stripped before
    proxying to peers (upstream #1215, commit `d34ddb2`; the conflicting test
    hunk presupposed #1172's separate log-stream endpoints and was trimmed —
    the assertions return when #1172 lands).
  - Decision-model detection: llama-server models whose listing reports only
    decision output are detected automatically (clef fixtures), and
    `decisions` joins the valid output modalities (upstream #1220, commit
    `b51dde4`).

### Changed

- Fixed the Settings page and header tooltip showing "unknown" for Version,
  Commit Hash, and Build Date: the UI's `versionInfo` store was never populated.
  It now fetches `GET /api/version` once at boot.
- The Stats page aggregates server-side from `/api/metrics/stats` instead of
  fetching `/api/metrics/activity?limit=999`, so per-model totals now cover the
  entire activity log rather than the most recent 999 requests. The stats
  endpoint gained `first_timestamp`, `last_timestamp`, and a per-model `models`
  breakdown (requests, tokens, cached tokens, average speeds, total duration,
  last used) computed in SQL.
- Re-established the fork on upstream `7a14664` (2026-08-31), inheriting the new
  scheduler, selectors, profiles, peer namespaces, `internal/matrix`,
  `internal/hw`, ComfyUI compatibility, `internal/store` (sqlite activity
  metrics), and the docagent/mcptools reference subsystem. The fork's
  differentiators were re-applied on top rather than merged commit-by-commit.
- Adopted upstream's sqlite `internal/store` for activity metrics, replacing the
  fork's file-based JSON metrics store.

### Added

- Sortable Stats page table: every column header sorts client-side (click
  toggles asc/desc, requests-descending default), mirroring the Activity
  table's `data-sort` + indicator pattern (folded from fork PR #19, fixes #18).
- Pin captures from the Activity page: each row's capture column gains a 📌
  button that persists the request/response into the sqlite store
  (`pinned_captures` table), where it survives memory-cache eviction until
  deleted via the pinned badge (with confirmation). `GET /api/captures/{id}`
  falls back to pinned captures, and activity rows expose `pinned` alongside
  `has_capture`.
- Anthropic Messages API translation (`internal/apiconv`): `/v1/messages` and
  `/v/messages` are translated to OpenAI chat-completions and back (buffered +
  streaming), with a `passthroughAnthropic` per-model opt-out.
- Ollama `/api/*` compatibility layer (`internal/ollama`) with a
  `passthroughOllama` opt-out and a `HEAD /` reachability probe.

### Removed

- The Svelte UI and its npm build step: the hand-authored vanilla-JS SPA under
  `internal/server/ui_dist/` is embedded via `//go:embed` (no build tag).

### Added (upstream UI feature port to the vanilla JS UI)

- Activity page rebuilt on the server-backed store: paginated
  `/api/metrics/activity` with server-side sorting, min/max-ID filters,
  live-refresh throttled on the SSE `activity` revision, store-computed
  `/api/metrics/stats` cards + histograms, in-flight requests table with
  cancel, and markdown export of the visible rows.
- SSE layer updated to the upstream event set (`activity`, entry-based
  `inflight`, `uiConfig`, `profileChanged`) — the old fork-specific
  full-metrics-payload events no longer exist server-side.
- Models page: profiles card (active profile, pin mappings, switcher),
  selectors card (targets/strategy/spillover), capability badges + context
  window per model, model-server open link.
- Model detail page (`/models/:id`): Activity / Logs (per-model stream) /
  Details (capabilities) tabs; param-aware hash router.
- Hardware page from `/api/hardware` with a copyable plain-text summary;
  Settings page (theme mode, capability-tag toggle, build info).
- Logs: ANSI color rendering (SGR → styled spans, theme-aware palettes).
- Playground: Load Test tab (concurrent streaming requests with Gantt-style
  phase timeline, drag-to-reorder result cards) and Help tab — the docs agent
  over the server's MCP tools (`/api/mcp`) with a full agent loop
  (tool-call accumulation, sanitize-on-reload, max-iterations continue).
- perf: sysfs GPU provider (Intel xe/i915 + generic hwmon/fdinfo) with hwmon
  reads throttled to 5s while the GPU is active, so hosts without
  nvidia-smi/rocm-smi/LACT (e.g. Intel Arc) get GPU telemetry and idle cards
  stay runtime-suspended. Cherry-picked from the fork's `intel-card` branch.

### Fixed

- Intel discrete GPUs (Arc / Flex) on the Hardware page no longer report
  "Shared System" memory with no capacity: a new `xpu-smi` (Intel XPU Manager)
  probe supplies the dedicated VRAM size and merges over the sysfs record by
  PCI address, matching the existing `nvidia-smi`/`rocm-smi` probes. Applies
  when the driver does not expose `mem_info_vram_total` in sysfs. Follow-up
  fix for a regression in the first cut: the sysfs probe looked for render
  nodes under `/sys/dev/dri` (which does not exist), silently dropping every
  sysfs accelerator record — Architecture and Power Limit showed "Not
  detected" on hosts where they had worked before. Render-node lookup is back
  to `/dev/dri`, guarded by a fixture test with disjoint sysfs/dev roots. The
  xpu-smi probe now also derives Architecture from the reported PCI device
  ID, the Arc Pro B65/B70 model names were added, and the swapped B50/B60
  entries were corrected (per the pci.ids database).
- Activity page rows render again. The pin-button change referenced
  `pinningId` from `cellHtml`, a module-scope function where that variable does
  not exist, so any row with a capture threw a `ReferenceError` and the
  refresh's `catch` left the table empty. `pinningId` is now passed to
  `cellHtml` like `loadingCaptureId`.
- Intel GPU hardware detection now reports an architecture (and, for Battlemage
  discrete cards, a model) on Linux by mapping the PCI device ID to a generation
  codename — DG1, Alchemist, Battlemage, and recent integrated Xe (Tiger/Rocket/
  Alder/Meteor/Arrow/Lunar Lake). Previously both fields showed "Not detected"
  because the sysfs detector never populated architecture and Intel leaves
  `product_name` empty.
- Apple GPU driver now shows "Metal" (with family version, e.g. "Metal 4")
  instead of "Not detected" on recent macOS. `system_profiler` renamed the
  Metal-support key to `spdisplays_mtlgpufamilysupport`; the detector now probes
  that alongside the older `spdisplays_metal*` spellings.
- Activity capture dialog: the header `×` and footer `Close` buttons both work
  again. The render bound a click handler to only the first `[data-close]`
  element via `querySelector`, leaving the other button dead.
- `cmd/vllm-wrapper` now cross-compiles for Windows: the `syscall.Kill` call
  (Unix-only) moved behind a build-tagged `stopProcess` helper
  (`stop_unix.go` / `stop_windows.go`), unblocking `GOOS=windows gosec`.
- Documented the DXGI COM interop `gosec` false positives in
  `internal/hw/dxgi_windows.go` (G115 HRESULT/LUID truncation, G103
  `unsafe.Pointer` vtable calls) with inline `#nosec` markers, so the newer
  CI `gosec` (v2.26.1) reports zero findings on the Windows target.
- `TestProcessCommand_TTL_IgnoresWebsocket` no longer deadlocks (10-minute CI
  timeout): its mock upstream now blocks only on the real websocket upgrade,
  so the fork's `/props` reasoning-budget startup probe is answered instead of
  tripping the block-until-released path.
- `TestDirWatcher_MissingDirRecovers` no longer fails on Windows CI: the
  mid-run directory removal retries briefly to tolerate the transient Windows
  sharing violation when the watcher is polling the directory concurrently.
- `TestConfig_LoadWindows` no longer fails on Windows CI: its expected `Config`
  was missing the normalized `pricing:` defaults (`currency: USD`,
  `usdToINR: 95`) that `Load` now applies, unlike the already-updated posix
  twin of the test.

### Security

- Handled every `gosec` G104 unhandled-error finding explicitly and added
  `ReadHeaderTimeout` to every `http.Server` (G112). `make gosec` reports zero
  findings across `GOOS=linux/darwin/windows`; remaining findings are documented
  false positives in [docs/gosec-suppressions.md](docs/gosec-suppressions.md).
- Fixed a GitHub Actions shell-injection in `release.yml` (untrusted
  `workflow_dispatch` input now passed via `env`).
