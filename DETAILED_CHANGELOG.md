# Detailed Changelog

Long-form, dated entries — what / why / how / verification — newest first.
High-level summaries live in [CHANGELOG.md](CHANGELOG.md).

---

## 2026-12-22 — Fleet GPU TEMP graph + gpu_stats time-series fix

**What.** The first hardware graph on /fleet peer cards is now GPU
temperature (full-width card, 0–100°C scale, current reading as
label). Getting there uncovered a backend bug: `gpu_stats` carried no
history at all.

**Root cause.** `seriesToLegacySnapshots` (internal/server/perf_legacy.go)
keyed GPU snapshots by device ID and overwrote one struct per tick, so
the payload held one snapshot per GPU (latest values, shared
timestamp) while `sys_stats` was a genuine per-tick series. Every
frontend consumer that renders `gpu_stats` as a time series — the
fleet VRAM/GPU sparklines (suppressed by the `values.length < 2`
guard, so they never rendered against a real backend) and the
Performance page's GPU charts — silently lost. Found by the fresh-eyes
review, which executed the serializer to disprove the per-tick premise
my first frontend-only change assumed.

**Fix.**
- perf_legacy.go: GPU snapshots keyed by (device ID, tick), emitted in
  time order with stable device order within a tick; comment updated.
- fleet.js: `perfSeries` folds `temp_c` per tick, averaged over the
  GPUs reporting (a `temp_c` of 0 is an unreported reading — Go
  serializes the int unconditionally; same sentinel as
  performance.js's `vram_temp_c > 0`); GPU TEMP `sparkCard` leads with
  `fleet-spark--wide` (`grid-column: span 2`) so the fixed 2-column
  grid stays even (temp row 1, CPU+RAM row 2, VRAM+GPU row 3; peers
  without temp keep the aligned 2×2).
- `newpages.css`: `.fleet-spark--wide`.
- perf_legacy_test.go: `TestSeriesToLegacySnapshots_GPUTimeSeries`
  (2 GPUs × 2 ticks → 4 snapshots, ordering + values); selftest fleet
  mock now 2 GPUs × 2 ticks incl. one `temp_c: 0`, asserting the
  average (66°C), the unreported-exclusion, TEMP-first order, and the
  GPU util average (55%).

**Verification.** `go test ./internal/server/ ./internal/perf/` 678
passed; selftests 180/180; playwright screenshots (1440px) show GPU
TEMP leading with the current reading; `aidc-scan` clean; `go vet`
clean (staticcheck unavailable in this container).

---

## 2026-12-22 — /activity + /fleet layout fixes, inert window switcher

**Symptom.** On /activity the window-overview charts had broken text:
y-axis tick labels clipped at the SVG edge, the bottom-left corner a
mush of three overlapping labels ("0" tick + "from" time + first bucket
label), and the weekday×hour heatmap scaled ~2x with day names cut off.
Clicking the 1H–30D window buttons did nothing (silent TypeError). On
/fleet the spark cards wrapped unevenly (3+1 with an orphan GPU card)
and peers without hardware graphs stretched into huge blank boxes.

**Root cause.**
- Charts: `timelineSVG`/`heatmapSVG` reused `.hist-label` (26px in
  viewBox units — sized for the wide token histograms that render at
  ~0.55x). In the 1200-wide timeline (~1.14x) 26px tick text overflowed
  `PAD.left=44`; the heatmap (666-unit viewBox) rendered ~2.05x at
  1440px.
- Switcher: `window_.update(w.id)` passes a string to `update(fn)`, so
  `"30d"("7d")` threw before the refetch; the store has `set()` for
  values.
- Fleet: `repeat(auto-fit, minmax(11rem, 1fr))` wraps unevenly at some
  card widths; the peers grid's default `stretch` inflated graph-less
  cards.

**Fix.**
- `activityGraphs.js`: dedicated `ag-tick` class (16px), `PAD`
  44→64 left / 18→26 bottom, bucket labels skip i=0 (landed on the
  "from" corner) and skip labels within reach of the "to" corner (30d
  daily buckets label i=n-2 otherwise); heatmap gutter 34→44 and
  `ag-svg-heat` caps width at 40rem (~0.95x); window buttons use
  `window_.set(w.id)`.
- `app.css`: `.ag-tick`, `.ag-svg-heat { max-width: 40rem }`.
- `newpages.css`: `.fleet-sparks` fixed `repeat(2, minmax(0, 1fr))`
  (+`min-width: 0`), `.fleet-grid { align-items: start }`.

**Verification.** Playwright harness (route-mocked `/api/fleet`,
`/api/metrics/*`) screenshotted both pages at 1440/900/2600px before
and after; label geometry asserted via DOM dump on the 30d window
(last tick x=985 vs corner at 1192, no overlap). Selftest regression
added for the window switcher — fails on `update()`, passes with
`set()`. 180/180 selftests green; `aidc-scan` clean.

**Notes.** The switcher bug was found *by* trying to verify the label
fix on the 30d window — the click never refetched. `update()` misuse
sweep over all of ui_dist found this single occurrence; everything
else passes a function.

---

## 2026-12-22 — Activity page: fix `deletedCaptureIds` ReferenceError

**Symptom.** The `/activity` page logged, on every refresh:

```
activityTable.js:454 Failed to refresh activity:
  ReferenceError: deletedCaptureIds is not defined
    at cellHtml (activityTable.js:114:7)
```

and the table stayed empty/stale. (The accompanying `table-sort.js`
and `contentscript.js`/ObjectMultiplex console errors come from browser
extensions — `table-sort.js` has never existed in this repo — not from
the UI.)

**Root cause.** `cellHtml` is a module-level helper, but the Capture
column branch (`activityTable.js`) read `deletedCaptureIds.has(m.id)`,
where that Set is a `const` declared inside `ActivityTable()` — out of
scope for module code. Any render with rows threw; `refresh()`'s
try/catch swallowed the error after logging it. The `ui-selftest` suite
never caught it because it had no ActivityTable tests, and a live
selftest server with zero activity rows takes the empty-message early
return in `renderBody()`.

**Fix.** Pass `deletedCaptureIds` into `cellHtml` as a parameter, the
same way `loadingCaptureId`/`pinningId` already are. Per-instance state
stays per-instance (two mounted tables no longer risk sharing it).

**Tests.** Added two groups to `internal/server/ui_dist/__selftest.html`:
"activity table — row rendering" (mocks `GET /api/metrics/activity`
with two rows — capture present vs. absent — mounts `ActivityTable`,
asserts rows render, model links/capture buttons land on the right
rows, speeds format, pagination totals) and "activity table — deleted
capture badge" (drives the full flow: View → capture dialog → Delete
with `window.confirm` stubbed → row shows the transient `deleted`
badge → next refresh restores the View button).
Verified the row-rendering test fails on the unfixed code
(`expected 0 === 2`) and passes with the fix.

**Commands.**

```
go build -o build/llama-swap .
python3 scripts/ci/ui-selftest.py --url http://127.0.0.1:8081   # 178/178 green
aidc-scan                                                        # clean
```

**Notes.** `deletedCaptureIds` still clears on every refresh
(`refresh()`), so a deleted capture shows "deleted" only until the
next fetch — that behavior is unchanged, it simply works now.

---

## 2026-12-22 — Fleet page hardware view (issue #31 feedback)

**What.** Per-peer hardware graphs and state on the Fleet tab: CPU, RAM,
VRAM, GPU-util sparklines, disk available, and which models are loaded.

**How.**
- perf: disk.total/disk.free system metrics sampled by sysmon (gopsutil
  disk.Usage on the process filesystem).
- perf_legacy: sys_stats gain disk_total_mb/disk_free_mb.
- fleet: live peers forward /api/performance (trimmed to the last 40
  ticks per series — re-emitted from raw JSON after the first version
  marshaled gjson.Result structs and dropped every field) and /running
  (model+state only).
- ui: sparkline cards + Disk line + Loaded: models row; VRAM/GPU sparks
  render only when the peer reports GPUs.

**Verification.** fleet tests (classification, passthrough, non-leak,
trim), legacy adapter disk mapping test, sysmon fixture tests updated;
two-instance live fleet verified in Chromium (mem/CPU/disk live values,
176/176 selftests green).

## 2026-12-22 — Hotfix 4: BusyCheckHold race (Windows CI round 2)

**Root cause.** Busy() returns true while a busy-check kick is pending
(kickSeq != probedSeq), so the test's first Eventually passed before the
poller had observed busy=true. The test then flipped the queue to empty;
the poller's first probe saw that, busyActive never went true, no hold
was armed (busyUntil stayed 0), and the "must stay busy during the
hold" assertion failed. Fast Linux machines won the schedule race; slow
-race Windows runners lost it.

**Fix.** The test now waits for the poller to have OBSERVED busy=true
(busyActiveFlag() && Busy()) before flipping the queue, and the hold
assertions observe windows (Never !Busy for 1s inside the 2s hold, then
Eventually !Busy within 4s) instead of point-in-time checks. Verified:
BusyCheckHold x10 plus the whole process package x3, all green.

## 2026-12-22 — Hotfix 3: two Windows-only test failures (PR #32 CI)

1. auth: writeAuthFile retries os.Rename on Windows ("Access is denied")
   — Windows denies renaming over a file another goroutine holds open,
   and the concurrent-reload test's reader does exactly that.
2. config: TestConfig_LoadWindows now resets the derived peerModels
   index before the whole-struct comparison, mirroring the posix twin
   (LoadConfig initializes the index since the peer-catalogs port).
Both are Linux-invisible; GOOS=windows go vet type-checks them.

## 2026-12-22 — Hotfix 2: flaky streamed tool-call test (Windows CI)

**Symptom.** go-ci-windows failed with exit 2 on PR #32 (head 330b9bf).

**Root cause.** `toolCallsFromSSE` built its records by ranging over a
Go map — iteration order is randomized — while
`TestExtractToolRecords_StreamedCallsAccumulatePerIndex` asserted the
records in `CallIndex` order. The test passed `-short` runs by luck and
failed full-suite runs; reproduced locally with
`go test -count=1 ./internal/...`.

**Fix.** `toolCallsFromSSE` now collects the stream indexes, sorts them,
and emits the records in `CallIndex` order — deterministic for the test
and for API consumers reading activity metadata downstream. Verified
with 4 consecutive full-suite runs (all green).

## 2026-12-22 — CI wiring: UI selftests via Playwright

**What.** The browser test suite embedded in the UI
(`internal/server/ui_dist/__selftest.html`, 175 checks) now runs in CI:
`.github/workflows/ui-selftest.yml` builds the binary, starts it with a
minimal test config, and drives `scripts/ci/ui-selftest.py` (Playwright +
headless Chromium).

**Why.** The blank-UI hotfix shipped because the selftest page is
browser-only and nobody ran it. Two guards now close that gap: the Go
import-graph test (part of go-ci) and this workflow.

**Design notes.**
- The selftest page imports its own module set and never loads
  `main.js`/`signinGate.js` — proven by running the suite against a
  deliberately broken build: 175/175 green while the UI was blank. So the
  runner has a dedicated app-mount phase: load `/ui/`, assert `#app`
  mounted, zero console errors, zero 4xx/5xx subresource requests. That
  phase catches the blank-page class; the selftests catch behavioral
  regressions.
- Probe-hardening from the review loop: the peer-response drain in the
  fleet probe and this runner both bound reads; the runner fails when
  fewer than `--min-tests` (default 150) tests ran, so a silently empty
  page can't pass.
- The workflow follows the house style: pinned action SHAs, path
  filters (ui_dist, ui*.go, the runner script, the workflow itself),
  Linux only, server logs on failure, server always stopped.
- `make ui-selftest` runs the same thing locally (config printf order
  fixed before first use: config is written before the server starts).

**Verification.** The committed runner script was executed against the
built binary in this container: PASS (175/175, exit 0) with the fixed
UI, and FAIL (exit 1: empty #app + the 404 on /ui/uiAuth.js) against a
deliberately broken rebuild. The workflow YAML parses; the recipe's
shell logic was executed directly (make itself is not installed in this
container — worth a local `make ui-selftest` sanity run).

## 2026-12-22 — Hotfix: blank web UI (bad import in signinGate.js)

**Symptom.** The web UI rendered an empty `#app`: `/ui/uiAuth.js` 404,
`/ui/js/uiAuth.js` 200.

**Cause.** `js/signinGate.js` imported `"../uiAuth.js"` — resolving one
directory above `js/` — instead of `"./uiAuth.js"`. ES module graphs fail
wholesale on one unresolvable specifier, so `main.js` never executed.

**Fix.** Corrected the specifier, and added
`TestServer_UIModuleImportsResolve` in `ui_test.go`: it walks every
`.js` file in the embedded UI (fs.WalkDir over the embed FS rooted at
ui_dist), extracts relative import specifiers (static `from`/`import`
and dynamic `import()`), resolves them against the module's directory,
and fails on any that do not exist or escape `ui_dist`. The
`found < 100` floor guards against the walk silently covering nothing.

**Verification.**
- Regression proven both ways: reintroducing `../uiAuth.js` fails the
  test with a precise message; the fixed import passes.
- Real-browser verification with Chromium (Playwright, headless) against
  the built binary (`build/llama-swap` + a test config): `#app` mounts,
  all 10 nav tabs render, zero console errors, zero 4xx subresource
  requests, and `/ui/__selftest.html` runs **175/175 UI selftests green**
  (including the new Tools & MCP and Fleet groups from #30/#31).

## 2026-12-22 — Hard session part 11: fleet tab (issue #31)

**What.** A Fleet UI tab plus `GET /api/fleet`: server-side probing of
every configured peer with live/upstream/unreachable classification, per
the user's decisions (reachable non-llama-swap peers shown as "upstream,
no stats"; hardware panels fetched for live peers).

**How.**
- `internal/server/fleet.go`: concurrent probes (semaphore 8, request
  context bounded), 3s version probe / 5s stats+hardware fetches
  (deliberately NOT the peers' 60s responseHeader timeout), URL joining
  via `ProxyURL.JoinPath` mirroring the ReverseProxy base-path semantics,
  API key injected with the same headers routing uses. A non-2xx or
  non-JSON version answer classifies "upstream"; transport errors are
  "unreachable" with the error text. 4s TTL cache shares one probe round
  across dashboards. Rows carry configured + catalog-discovered model IDs
  and the peer's catalog status (block 11). Proxy URLs and API keys are
  never serialized.
- Limitation: tailcat-transport peers need the tailcat dialer and are not
  probed by this plain client (documented in the handler comment).
- UI: `pages/fleet.js` (10s polling, per-peer cards, fleet totals over
  live peers only — each peer carries its own pricing so costs are never
  summed), NAV entry, `getFleet()`, CSS in newpages.css, selftest group.

**Verification.** `fleet_test.go`: classification (live/upstream/
auth-failing/dead), sort order, credential non-leakage, TTL cache shares
one probe round, empty-config shape. Full gate suite green.

## 2026-12-22 — Hard session part 10: tool & MCP stats (issue #30)

**What.** Inline extraction and persistence of tool call observations, a
Tools & MCP section on the Stats page, and the `toolStatsMaxRows`
retention knob (user decision: retention is independent of activity
pruning; both called + offered recorded; raw Anthropic passthrough
extraction deferred to phase 2).

**How.**
- store: `00013_create_tool_calls.sql` (activity_id, ts, model, tool_name,
  source, target, outcome called|offered, call_index) + 3 indexes;
  `ToolCallRepository` (Insert/Stats/Prune) with row-cap trimming at
  insert (`DELETE id < (Nth newest id)`); wired into `store.Store`.
- extractor `internal/server/toolstats.go`: offered from request `tools[]`
  (deduped), called from response `choices[].message.tool_calls[]`, legacy
  `function_call`, and streamed `delta.tool_calls` accumulated per index;
  source grouping via `mcptools.SplitName` + the `mcp__<server>__<tool>`
  convention; target = first of path/filePath/file_path/file/target_file/
  filename/notebook_path/paths[0], capped at 512 B; raw arguments never
  stored. Bounded at 64 records/request.
- swaputil: request bodies restored after parsing are now typed
  `MemBody` so server code can re-read an already-buffered body safely
  (`IsMemBody`/`ReadBufferedBody`); passthrough's memBody aliases it.
- metrics: `recordToolCalls` runs after the activity row is stored
  (needs `stored.ID`), re-reads the buffered request body when captures
  are disabled; failures warnf only.
- api: `GET /api/metrics/tools` (operator; ?model/?limit/?after/?before)
  + route-table entry + handler tests + e2e test (chat request -> store).
- ui: stats.js Tools & MCP card (three tables), api.js getToolStats(),
  CSS grid, __selftest.html group.

**Verification.** extractor/store/handler/e2e tests; docagent golden;
full gate suite green (32 pkgs, gosec x3 = 0, aidc-scan, gitleaks).

**Notes.** Called counts come from responses only — request-side counting
would multiply by conversation replay length. /upstream passthrough
requests record called tools but not offered (their bodies stream;
documented).

## 2026-12-22 — Hard session part 9: maxRequestBodyMB + passthrough hangup (#1249, #1424)

**What.** Ported the configurable request-body limit (#1249) and the
passthrough hangup detection that depends on it (#1424, fixes #1415).

**How.**
- config: `maxRequestBodyMB` (default 250, >= 1) + `MaxRequestBodyBytes()`;
  validation rejects 0/negative; schema entry, config.example.yaml section
  (docagent section-key list updated) and upstream's KB guide ported.
- contenttype: cap parameterized (`bodyTooLarge(maxBytes)`,
  `bodyTooLargeFrom` mapping `*http.MaxBytesError` to a 413); the model
  chain, translated dispatch (fork extension) and the tailcat guard pass
  `s.cfg.MaxRequestBodyBytes()`.
- #1424: new passthrough.go — `serveLocalPassthrough` pre-checks the
  global pause (fork: locks, not upstream's pause) and reads an HTTP/1.x
  body up to the limit before dispatch; over-limit bodies stream with the
  read part prepended; HTTP/2 and peer requests untouched; capture-read
  bodies are marked `memBody` by the metrics middleware so they are not
  copied twice. /upstream, /comfyui and /audiocpp dispatch through it.
- Tests: upstream's passthrough_test.go ported (hangup over HTTP/1.1 and
  HTTP/2, under/at/over limit, chunked, read error), config
  limit tests; whole-config test literals gained MaxRequestBodyMB.
- .gitleaksignore: config.example.yaml nodekey fingerprint re-lined after
  the example grew.

**Commands.** Full gate suite green (32 pkgs, gosec x3 = 0, aidc-scan,
gitleaks working tree + history clean).

**Notes.** This clears the last big upstream delta: #1506 and the usage
package were verified already synced this session.

## 2026-12-22 — Hard session part 8: capture deletion (#1431)

**What.** Ported upstream #1431: DELETE /api/captures/{id} plus the
capture-dialog Delete button and post-delete View-button hiding.

**How.**
- `deleteCaptureByID` on metricsMonitor ported verbatim (no request
  context: the repository adjusts its in-memory size total after the
  delete, so a hung-up client must not leave bytes counted). The store's
  `CaptureRepository.Delete` (RETURNING-based size accounting) already
  existed from the store block.
- Fork adaptation: {id} is the activity row ID (resolving the row's
  capture_id first), matching the fork's GET/pin/unpin convention and the
  UI; upstream addresses the capture ID string directly.
- Route registered `DELETE /api/captures/{id}` under grant.Operator;
  route-table coverage entry added.
- UI: `deleteCapture()` in api.js (tolerates 404 for already-pruned
  captures); captureDialog gains a confirming Delete button wired through
  `open(capture, {activityID, onDeleted})`; activityTable hides a deleted
  capture's View button until the next server refresh.
- `TestServer_HandleAPIDeleteCapture` ported, adapted: one store
  (s.metrics must not be swapped for a monitor with its own store, or the
  handler's activity lookup misses the row).

**Commands.** Full gate suite green (32 pkgs, gosec x3 = 0, aidc-scan,
gitleaks).

## 2026-12-22 — Hard session part 7: activity graphs + diagnostics (#1435)

**What.** Ported upstream #1435's server endpoints (`GET
/api/metrics/overview`, `GET /api/metrics/diagnostics`) and a vanilla
JS/SVG Activity-graphs UI; the store contracts and SQLite implementations
were already landed in the store block (block 6).

**Why.** Upstream's Activity page gained window graphs (requests/tokens
timelines, model share donut, hourly token heatmap) and diagnostics (token
ratios, latency, prompt-size speeds, route/task status groups, per-model
cards); the fork had the data layer but neither the API nor any rendering.

**How.**
- `activityGraphWindow` parses ?window= (1h/12h/24h/7d/30d; span+bucket
  pairs) and ?timezone=; handlers `handleAPIActivityOverview`/
  `handleAPIActivityDiagnostics` encode the store payloads; both routes
  registered under `grant.Operator`; repeated ?model= scopes graphs.
- Route-table coverage test entries re-added; upstream's
  `TestServer_ActivityGraphShortWindows` ported.
- UI: new `ui_dist/js/components/activityGraphs.js` (vanilla port of
  upstream's ActivityView/Graphs/TokenHeatmap/DiagnosticGraphs Svelte
  components): window segmented control, recorded-model chips (repeated
  ?model=), bucket timelines with error overlay, model-share donut,
  weekday x hour output-token heatmap (local time), token-ratio bars,
  latency p50/p95 overlay, prompt-size speed cards, route/task groups,
  per-model diagnostic cards. `api.js` gained
  getActivityOverview/getActivityDiagnostics; `pages/activity.js` mounts
  the component and refreshes it on SSE revisions/reconnects. CSS block
  appended to app.css. Dynamic strings escaped via escapeHtml (peer
  catalog model names are remote data).
- Heatmap renders only when an hourly series exists: the store emits
  hourly_tokens when the window bucket is coarser than an hour (7d/30d);
  the 24h window reuses its hourly buckets; the 1h (5-minute) and 12h
  (30-minute) windows intentionally skip the section.

**Commands.** `go build ./...`, `go test -short ./...` (32 pkgs ok),
`GOOS=linux|darwin|windows gosec` all 0, `aidc-scan` clean, gitleaks clean.

**Verification.** `TestServer_ActivityGraphShortWindows` (window math,
both endpoints), route-table entries enforced, 611 server tests pass.

**Notes.** Deliberately narrower than upstream's Svelte UI: no comparison
view or model dots; the fork's table/stats cards stay as-is.

## 2026-12-22 — Hard session part 6: realtime proxying + grant-aware model listing

**What.** Ported upstream's `/v1/realtime` websocket support (#1299/#1310)
and the grant-aware `/v1/models` listing that upstream's auth chain implies.

**Why.** OpenAI Realtime API clients (speech transcription over websockets)
could not reach models through the proxy; and after the auth port (block 8)
the model listing still showed every model to every key, unlike upstream
where a client's model picker matches its grants.

**How.**
- `internal/server/realtime.go` + `realtime_defer.go` ported verbatim: a
  read-only websocket frame tap wraps the hijacked connection
  (`realtimeConn`), a `realtimeSession` tallies tokens/session/replies/
  audio-seconds, and one activity row is filed when the socket closes.
  `deferRealtimeModel` holds dispatch until the first `session.update`
  names a model.
- `responseBodyCopier.Hijack` now records the 101 status and swaps in the
  tap; the metrics middleware meters `GET /v1/realtime` upgrades and calls
  `recordRealtime` (refused upgrades fall through to normal recording).
- `/v1/models` listing: ported `modelNameGranted`/`grantedModelID` and
  upstream's per-name checks — models, aliases (each checked on its own),
  peer FQNs, selectors and profile pinned names all filter by grants.
- Route-table coverage test: added the fork-only routes (ollama-compat,
  capture pinning, PWA assets, pricing) and noted upstream-only routes the
  fork defers (metrics overview/diagnostics with #1435, capture deletion).
- Windows gosec debt from earlier ports cleared: `d3dkmt_windows.go` and
  `pdh_windows.go` got per-line `#nosec` markers (Win32 syscall plumbing,
  bounded conversions, best-effort handle releases); realtime's
  RFC 6455-mandated SHA-1 handshake digest suppressed for gosec and
  semgrep. Ledger re-synced (G103 x23, G104 x22, G115 x22, new G401/G505).
- `.gitleaksignore`: fingerprints for synthetic keys in ported test
  fixtures and upstream-history test commits; working-tree and full-history
  gitleaks now both clean.

**Commands.** `go build ./... && go vet ./... && go test -short ./...`
(32 pkgs ok); `GOOS=linux|darwin|windows gosec ./...` all 0; `aidc-scan`
clean (semgrep/gosec/gitleaks); `gitleaks detect --no-git` clean.

**Verification.** New upstream tests pass: ws reader reassembly, oversized
skips, session tallies, token usage, end-to-end upgrade tunnel +
activity row (`TestServer_Realtime_*`), the deferred-model suite ported
from upstream's `realtime_defer_test.go` (session.update naming, unknown
model, 30s timeout, ping/close answers, disconnect cancel), and listing
filters (`TestServer_ListModelsFilteredByGrants`, `...FollowsPins`).

**Notes.** The realtime playground UI is upstream-Svelte only; the fork's
vanilla UI gets the feature via the API/SSE surfaces alone. Fork keeps its
legacy `/api/performance` contract; `metrics overview/diagnostics` arrive
with the activity-graphs block (#1435).

## 2026-12-21 — Hard session part 5: peer model catalogs

### What

Ported upstream #1363 — peers discover models from each other's listings.

- `internal/config/peer_models.go` (new): catalog config (`path`, `refresh`,
  `limit`, `transitive`), `add <regex>`/`remove <regex>` model rules,
  `normalizePeerModels` (an omitted models list defaults to discovery of
  everything the peer lists), `PeerModelIDs`/`PeerModelRecord`/
  `DiscoveryPeerFor`, and a shared atomic peer model index
  (`config.peerModels`) that catalog updates propagate to every Config
  copy holder.
- `internal/config/peer.go` replaced with upstream's: `ResolvePeerModel`
  served from the index, `ValidatePeerNamespace` covering literal +
  discovered models against local models/aliases/selectors/profile pins,
  and `Catalog` in PeerConfig.
- `internal/router/peer_catalog.go` (new): per-peer fetch loop with
  status tracking (source live/cache, fetched/attempt times, last error),
  store persistence via KeyValueRepository, manual refresh coalescing and
  rate limiting, and `Prune` interplay through `peerCatalogCacheTTL`.
- `internal/router/peer.go` replaced with upstream's by-member routing:
  FQN and bare-name routes, catalog models routed like literal ones.
- Server: `peer.StartCatalog(st.Cache(), onChange)` emits
  `PeerCatalogChangedEvent` (new swaputil event 0x0D) so model listings
  push again; new `/api/peers` and `/api/peers/{peer}/refresh` endpoints;
  `/v1/models` renders catalog records through `peerCatalogRecord`, which
  carries the peer's name/description/context/capabilities into
  `meta.llamaswap` (fork note: upstream's reasoning-shape normalization
  omitted — this fork's modelRecord predates it).
- UI-adjacent: `PeerModelIDs` used for candidate/model listings;
  `SelectorEnabled` gates fit selectors to the capacity router.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    aidc-scan

### Verification

- Upstream peer/peer_catalog tests green (peer.go 357 lines,
  peer_catalog.go 391 lines + ported suites).
- `peerRoutes` test helper mirrors the fork's FQN+bare routing model.
- Semgrep clean (test-fake upstream echo handlers suppressed inline);
  gosec 0 ×3 GOOS; gitleaks working-tree clean.

### Notes

- Upstream's peer_test/helpers reference `process.Status.Upstream`, which
  this fork's process plumbing does not populate yet (upstream fills it
  from in-process capcompat detection, #1290-era design). The fork's peer
  hint filling uses `hint.ForURL` of the peer's proxy host instead — same
  signal for remote providers.
- Remaining upstream deltas after this block: realtime (#1299/#1310),
  inference locking (#1521), perf UI, activity graphs UI.

---

## 2026-12-21 — Hard session part 4: perf monitors ported to upstream's pluggable architecture

### What

Ported upstream #1382 — the perf package rewritten as a Controller running
pluggable monitors (`internal/perf` top-level + `internal/perf/monitor`
subpackage, ~45 files verbatim), replacing this fork's single-Monitor
implementation.

- `internal/config/perf.go` replaces `performance.go`: `performance.monitors`
  entries (`use` + per-monitor settings: paths, socket, common
  `every`/`disableIdlePause` overrides), `disableIdlePause`,
  `Validate`, `MonitorNames`, `NewMonitorConfig`. Old `disabled`/`every`
  keys are unchanged so existing configs keep working.
- `internal/perf`: `Controller` (Start/Stop/UpdateConfig/SetActive,
  Snapshot/History of `[]Metric`, stream restart with doubling backoff,
  stale-monitor detection, prune), `auto.go` platform detection, `active.go`
  process-watch pausing (`perf.WatchProcesses`), `device.go`, `prune.go`.
- `internal/perf/monitor/`: per-tool monitors (sysmon, nvidia-smi,
  rocm-smi, lactd, mactop, ioreg, d3dkmt, sysfs, xpu-smi, testdata-smi)
  with upstream's full test suite and fixtures. The fork's sysfs provider
  lives on as `monitor/sysfs_linux.go` (originally a fork contribution
  upstream integrated).
- Server: `internal/server/perf_api.go` (upstream's Prometheus `/metrics`
  from Snapshot) + fork `perf_legacy.go` adapter translating metric history
  into the legacy `{sys_stats, gpu_stats}` contract so the vanilla
  Performance page is unchanged; `canSkipCaptures`-gated capture store
  already handled separately.
- `llama-swap.go`: `perf.NewController(cfg.Performance, monitor.New,
  proxyLog)` + `perf.WatchProcesses(perfMon)` (idle pausing follows model
  activity); `UpdateConfig` on reload unchanged.
- Removed: `cmd/monitor-test` (used the deleted old API), old perf files
  (monitor.go/monitor_unix.go/monitor_darwin.go/monitor_windows.go/
  prometheus.go/types.go/gpu_parse.go and their tests).

### Why

One monitor architecture, upstream's monitors and tests apply verbatim, and
future upstream monitor additions (intel_gpu_top #938 et al) become simple
copies. The fork's sysfs provider is preserved upstream-side in this shape.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- Upstream perf tests: Controller (29), monitor package tests (sysmon,
  nvidia-smi, rocm-smi, lactd, mactop, ioreg, d3dkmt, sysfs, xpu-smi,
  testdata) — all green.
- Config perf schema tests green (685 in package).
- Server suite green (545+): the /api/performance legacy contract is
  covered by `TestSeriesToLegacySnapshots_*` on the adapter.
- gosec 0 ×3 GOOS (new markers ledgered: G115 d3dkmt/testdatasmi driver
  counters, G204 operator-configured tool paths, G304 sysfs/PCI table
  reads, G104/G703 best-effort writes/deadlines); semgrep clean;
  gitleaks working-tree clean.

### Notes

- `cmd/monitor-test` was removed with the old API it exercised.
- Upstream's Svelte Performance page consumes the series API; this fork's
  vanilla page keeps the legacy snapshot shape via `perf_legacy.go`, so
  the charts needed no changes.

---

## 2026-12-21 — Hard session part 3: auth hooks, grants and UI sign-in sessions

### What

Ported upstream's auth subsystem (#1420, #1428, #1429, #1449, #1453, #1492,
#1497, #1506, #1510) — the largest remaining structural delta.

- `internal/auth` (+ `auth/grant`) ported verbatim: hook chain
  (allow/anonymous/apiKeys/authFile), Identity with sealed grants,
  `grant.Bag` kinds (inference, model patterns, operator, upstream,
  skipCapture, allowHeaderFlag), authFile with `sha256:` hashed keys
  re-read at most every 2s, grant hooks (sourceIP, keyName, header,
  tailcatNode, rules with `&`/`|` expressions), header-flag
  stripping/propagation.
- `internal/config`: `auth:`/`grants:`/`ui.session` blocks,
  `EffectiveAuth()` (legacy `apiKeys:` converts to a single apiKeys hook —
  unchanged behavior for existing configs), `validateAuth` mutual-exclusion
  and allow-last ordering, `UI.Session.Validate` with the
  `ui.session.<field>` error prefix, `decodeStrict` helper, and
  `RedactedYAML` redaction of auth `keys:` and grant-hook header values
  (including `when:` expressions via `render(true)`).
- `internal/swaputil`: `KeySource` + `ExtractAPIKeyWithSource`.
- `internal/server`: `CreateAuthMiddleware(hooks, grantHooks, sessions,
  logger)` with cross-site-Basic rejection (#GHSA-g4gp-qf3f-4x4w);
  `uiSessions` (sign-in/probe/renew/sign-out, AES-GCM sealed cookie,
  rate-limited sign-in, SSE stream end-at-session); `route_table.go`
  granting routes (public / Inference / Operator / Upstream / Model
  checks in dispatch); `canSkipCaptures` gates the capture store; the UI
  itself is public and gated by the session probe.
- Fork UI: `uiAuth.js` (port of upstream's uiAuth.ts) + `signinGate.js`
  gate page; a global fetch interceptor opens the gate on any 401/403 from
  `/api/`, `/v1/`, `/upstream/` — no per-call-site changes.
- `-validate` builds the auth hooks (upstream #1453).

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    go test ./internal/auth/... ./internal/config/ ./internal/server/
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- internal/auth + grant: upstream's full test suite green (109 tests).
- internal/config: auth/grants/ui.session tests green (671 total).
- Server suite green (545+): auth middleware via legacy apiKeys compat,
  capture-pin lifecycle under grants, UI-session flows ported where
  applicable (the vanilla-UI gate is fork-authored; upstream's Svelte
  SessionGate has no equivalent here).
- gosec 0 ×3 GOOS (ledger updated: G115 ×36 with ui_auth seal/unseal
  round-trip note, G124 ×3 computed cookie attributes, G407 ×1 nil-nonce
  AES-GCM, G304 ×12 authFile read); semgrep clean; gitleaks working-tree
  clean.

### Review fixes (fresh-eyes subagent)

Covered in-session: logmon nil-logger panic (nil-receiver guard added),
hand-built test Servers missing authHooks (mustAuthHooks helper),
routes()-time hook rebuild so tests that replace s.cfg re-read the chain.

### Notes

- Upstream's Svelte SessionGate has no direct equivalent here; the fork's
  gate is authored for the vanilla UI in signinGate.js.
- upstream's `/v1/realtime`, pause/resume locks and capacity router remain
  queued; this port kept the fork's route inventory with grant mapping.

---

## 2026-12-21 — Hard session part 2: usage parsing ported to internal/server/usage

### What

Completed #1292's parser half, now that the store fields (task/route) and
the `internal/hint` package exist (batch 6).

- `internal/server/usage` ported verbatim from upstream main (v285-era
  final state, which already contains everything batch 5 carried inline):
  15 upstream-specific extractors + auto + openai/anthropic readers, 35
  fixture files, and upstream's 295-test suite. The batch-5 inline
  adaptations (FastFlowLM rates, Hipfire timings, 1Cat-vLLM timings, audio
  quiet-skip, #1399 prefill semantics) are all in this final state — the
  inline versions were deleted.
- `metrics.go`: `record()` now resolves the request's upstream
  (`hint.From` filled by dispatch; local fallback via the new
  `capcompat.Service.Upstream` reading the cached detection; peers via
  `hint.ForURL` of the peer proxy host) and hands the response body to
  `usage.Extract`. The fork's #1231 wall-clock prompt-rate fallback for
  zero-output requests is preserved as a post-extract step.
- `parseMetrics`, `buildMetrics`, `processStreamingResponse`,
  `extractUsageTokens`, `usagePaths`, and `hasJSONBody` removed (~270
  lines) — superseded by the package (Extract's MIME guard covers #1393;
  llamaserver.go covers /infill; omlx/tabbyapi/fastflowlm/hipfire/vllm
  cover the batch-5 rate sources).
- Old parse-level tests removed; new fork tests: wall-clock fallback via
  `record()`, non-JSON quiet/warn split, task/route/peer hint recording.

### Why

One parser, upstream's tests, upstream's future fixes apply verbatim. This
was the last structural gap; remaining upstream deltas (auth chain, perf
rewrite, realtime, capacity router) are independent feature sessions.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    go test ./internal/server/usage/      # 295 upstream tests
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- 295 usage-package tests green (upstream's own fixtures).
- Server suite green (545, minus the removed parse-level tests, plus the
  new wall-clock/non-JSON/hint tests).
- gosec 0 ×3 GOOS; semgrep clean; working-tree gitleaks clean.

### Notes

- `metricsMonitor` gains an `upstreamOf func(modelID) hint.Upstream`
  callback wired to `capcompat.Service.Upstream` (reads the cached
  detection; nil-receiver safe). Upstream fills it from process-status
  plumbing instead — a future alignment when the capcompat service rework
  session lands.
- /v1/realtime recording (upstream's recordRealtime + websocket handling)
  remains not carried.

### Review fixes (fresh-eyes subagent, applied in-session)

- **M1**: `capcompat.Service.Upstream` bypassed the memo (one store read per
  metered request, re-querying forever for unsupported upstreams) — now
  served from the memo with `memoEntry.upstream` populated on every fill
  path (Lookup, Upstream, Refresh success/miss).
- **M2**: dead `hasJSONBody` with a corrupted doc comment deleted —
  `usage.Extract` gates content types itself.
- **L1**: dead `/v1/videos/{video_id}` pattern keys dropped from
  `meteredRoutes` (GET/DELETE routes the middleware never meters).
- **L2**: duplicated metadata/selector block in `record()` removed
  (`newEntry` owns it).
- **L3**: orphaned comment blocks from the test rewrite removed.
- **L4**: wall-clock fallback numerator switched to uncached tokens
  (clamped), matching `TokenMetrics.PromptPerSecond`'s documented
  semantics.

---

## 2026-12-21 — Hard session: store ported to upstream's repository architecture (+ hint, persisted captures)

### What

The biggest port of the catch-up: `internal/store` replaced by upstream's
contracts + backend split (#1122 final state at v285-era main), captures
persisted (#1294), read/write pool split (#1486), and #1292's hint plumbing.
~2000 lines of upstream code taken verbatim, ~600 lines of fork adaptation.

**New layout**

- `internal/store` — contracts only: `Store` interface grouping
  `ActivityRepository` / `CaptureRepository` / `KeyValueRepository` /
  `CacheRepository`, plus the domain types (ActivityLogEntry now carries
  `Task`/`Route`/`PeerID`/`CaptureID`; TokenMetrics gains `DraftRounds`,
  `PromptMs`, `DecodeMs`, `QueueMs`, `CacheRestoreMs`, `ReasoningTokens`)
  and the Overview/Diagnostics contracts for the (future) activity-graphs
  session.
- `internal/store/sqlite` — the backend (upstream verbatim): two SQLite
  files (activity+cache+key_values; captures separate so blobs never share
  the activity file), goose-managed migrations, read/write pool split
  (#1486), capture repositories with size accounting (#1294).

**Fork migrations reconciled** — the fork's five pre-port files are kept
verbatim (existing databases have their goose version rows); upstream's
00004–00010 land as fork 00006–00012 with identical content, and fork
00013 (`pins`) goes in the captures database as capture_migrations 00002.
Pre-port databases migrate in place: goose applies everything above the
recorded maximum; `pinned_captures` (fork 00002) is left behind and
imported by the server.

**Fork extensions carried into the new architecture**

- Pins: `CaptureRepository.Pin/Unpin/PinnedIDs` backed by a `pins` table in
  the captures DB; `Prune` excludes pinned captures; `Delete` cascades the
  pin. The UI contract is unchanged (pin/unpin by activity row ID; the
  handlers resolve the row's capture ID).
- Stats page: `ActivityStats` gains `FirstTimestamp`/`LastTimestamp`/
  `Models []ActivityModelStats`; the sqlite backend computes them
  (ported from the old store's queries; per-model speed averages only over
  rows that reported rates).
- `ActivityRepository.Get(ctx, id)` (fork) for the pin handler.
- `store.ActivitySortColumn` kept; the sort-key list merged (fork's
  `duration` + upstream's task/phase keys).
- `ActivityLogEntry.Pinned` overlay preserved.

**Server rewiring**

- `server.New` takes `store.Store` (interface); metrics monitor too.
- Capture flow (upstream #1294 model): `store.NewCaptureID(timestamp)` →
  `Captures().Put` → activity row inserted with `capture_id` (capture
  BEFORE insert — required so the row carries its ID); `Captures().Prune`
  bounds total size by `captureBuffer`. The RAM cache tier was removed.
- Activity pruning keeps the in-memory-store-only guard (upstream parity,
  restored during review): a disk store never truncates history to
  `metricsMaxInMemory`; capture pruning always runs (bounded disk).
- `internal/hint` (upstream #1292): metrics middleware creates the hint
  context; `localPeerHandler` records local-vs-peer + peer ID;
  `meteredRoutes` maps endpoints to `hint.Task` (fork adds `TaskVideo` for
  the /v1/videos surface; upstream's realtime route is not carried).
- `MigrateLegacyPinnedCaptures` (server, startup + reload): reads the
  legacy `pinned_captures` blobs (zstd+CBOR of the OLD int-ID struct —
  decoded via a legacy-shaped struct because fxamacker keys by field
  name), stores each under a fresh capture ID, pins it, links the
  activity row's `capture_id`, and clears imported legacy rows. Skipped
  when captures are not persisted (in-memory pins would vanish on
  restart); per-row failures keep the legacy row for retry.
- `config.store.persistCaptures` + `CapturesPath()` (upstream): captures DB
  path derived as `<path>_captures`; default off (memory captures).
- `sqlite.New(path, capturesPath)` with goose `Up` above the recorded
  version — pre-port databases migrate without data loss for activity rows.

### Why

This was the last structural gap to upstream: every future port (activity
graphs #1435, capture deletion #1431, pause locks #1521, task-aware
Activity views) is built on this layout. Porting it now — adapted rather
than verbatim, because upstream's server is interwoven with the auth chain
that lands in its own later session.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...
    aidc-scan ; gitleaks detect --no-git

### Verification

- Upstream's sqlite backend test suite (70 tests: sqlite/activity/
  captures/cache/keyvalue/load/tailcat) runs green against the fork's
  migration chain.
- Fork extension tests (6): Stats fork fields + rollups, Activity.Get,
  pins (pin/unpin/prune-exempt/unknown-ID), legacy fork database migration
  (hand-built legacy schema → new chain applies, old row readable).
- Server suite (616) green: activity listing/overlay, capture view/pin/
  unpin lifecycle rewritten for flag semantics, record() ordering
  (capture-before-insert — caught by the failed-request-capture test).
- Legacy pins import: decode via legacy-shaped struct (int ID) verified by
  construction; best-effort with warnings, never blocks startup.
- gosec 0 ×3 GOOS (ledger: G202 re-enters at ×7 for the sqlite backend's
  placeholder-built queries, G104 grows to ×14 for upstream's error-path
  closes — both ledgered); semgrep clean; working-tree gitleaks clean.

### Review fixes (fresh-eyes subagent — three data-loss bugs caught, all fixed)

- **H1**: the prune's `DELETE ... WHERE rowid <= cutoff` would have removed
  pinned captures sitting below the walked range and corrupted the size
  accounting (phantom excess → runaway deletes). Now deletes exactly the
  walked rows by ID; regression test pins a capture at the oldest rowid
  below the cutoff.
- **H2**: activity pruning ran unconditionally, truncating disk-backed
  history to `metricsMaxInMemory` on first insert after upgrade. The
  `IsInMemory()` guard is restored (upstream parity).
- **H3**: the legacy-pins import lost pins in three ways — it wiped legacy
  rows even when captures were memory-only (guaranteed loss on the default
  config), deleted rows whose store write failed, and never linked
  captures back to activity rows (invisible in the UI). Now: skipped
  without `persistCaptures`, per-row delete only after a successful
  import, `capture_id` back-linked, kept-row counting, import also runs on
  the reload path.
- M4: legacy-import test suite added (int-ID blob decode, pin+link+clear,
  undecodable-drop, memory-only skip, API visibility); L6: video paths
  added to the task backfill; L7: `.UTC()` on the fork Stats timestamps;
  M5: capture reads bounded by a 10s context.

### Notes

- The `internal/server/usage` extraction (#1292's parser half) is now
  unblocked and queued next: the store fields (task/route) and hint package
  it needs are in place. Our batch-5 inline parser is behaviorally richer
  than upstream's at #1292, so the extraction rebase folds later upstream
  commits (#1369/#1377/#1288 already carried inline).
- Upstream's Overview/Diagnostics SQL is ported but has no fork UI yet —
  it arrives with the activity-graphs session.
- Capture pruning uses `captureBuffer` (MB) for both memory and disk
  modes; pins exempt.

---

## 2026-12-21 — Upstream catch-up batch 5: metric upstreams (FastFlowLM, Hipfire, 1Cat-vLLM) + audio metrics fix

### What

Ported the user-visible value of four upstream commits that upstream built
inside its `internal/server/usage` package — adapted into this fork's
`buildMetrics` parser, because the usage package itself (#1292) depends on
the deferred sqlite-store refactor, `internal/hint`, and the capcompat
service rework (the full extraction belongs to that hard session).

- FastFlowLM (#1369): `usage.prefill_speed_tps` /
  `usage.decoding_speed_tps` read as fallbacks in the usage block (tabbyAPI
  and oMLX rates keep precedence; llama-server timings and vLLM metrics
  still override). `capcompat` gains a `fastflowlmProber`
  (`owned_by: FastFlowLM`, listing-only caps) that matches even when the
  listing omits context length.
- Hipfire (#1288): `timings.prefill_tok_s` / `timings.decode_tok_s`
  override the llama-server timing reads and are overridden by vLLM
  metrics; `timings.latency_ms` raises `durationMs`. `capcompat` gains a
  `hipfireProber` (no context length advertised; listing-only caps).
- 1Cat-vLLM (#1377): `usage.timings.prefill_s` / `decode_s` fill only rates
  still unknown; prompt rate = uncached prompt tokens over prefill_s
  (NaN/Inf guarded), generation rate = output tokens over decode_s; the
  top-level metrics object wins when both exist.
- Audio metrics (#1393, #1386): `hasJSONBody` content-type guard —
  explicitly non-JSON responses (audio/wav, text/plain, images — anything
  MIME-parseable that is not JSON) record minimal metrics at debug level
  (with content type and path) instead of the invalid-JSON warning;
  missing Content-Type, or one that fails MIME parsing, keeps the parse
  attempt. (The realtime and `input_token_details` parts of #1393 belong
  to paths this fork does not carry yet.)
- #1399 (vLLM prefill rate): verified already-correct here — our TTFT
  block never subtracted queue time, which upstream only started doing
  inside the usage package.

Behaviour fix found during the port: the llama-server timings reader
clobbered `inputTokens`/`outputTokens`/rates with zeros for ANY top-level
`timings` object, including the new foreign ones. Added a shape gate
(prompt_n / predicted_per_second / prompt_ms present) so the block only
applies to llama-server timings.

### Why

Users on FastFlowLM, Hipfire and 1Cat-vLLM get correct Activity rates and
capability detection without waiting for the usage-package architecture;
ComfyUI-adjacent audio endpoints stop spamming invalid-JSON warnings.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- `TestServer_BuildMetrics_FastFlowLMRates` (fallback + precedence),
  `_HipfireTimings` (override llama timings, overridden by vLLM, latency
  floor), `_OneCatVLLMTimings` (uncached/prefill_s math, metrics wins),
  `TestServer_RecordMetrics_NonJSONResponsesSkippedQuietly` (audio quiet,
  untyped invalid bodies still warn),
  `TestCapcompat_DetectHipfire` / `_DetectFastFlowLM` (listing fixtures).
- Full `go test -short ./...` green; vet clean; gosec 0 ×3 GOOS; semgrep
  clean; working-tree gitleaks clean.

### Notes

- The `internal/server/usage` extraction (#1292) + `internal/hint` +
  activity task/route store fields remain coupled to the sqlite hard
  session; this batch deliberately takes only the parser behaviour so the
  later refactor starts from correct numbers.

---

## 2026-12-21 — Upstream catch-up batch 4: busyCheck

### What

Ported open upstream PR #1253 (fixes upstream issue #1252): a per-model
`busyCheck` that keeps a model loaded while its upstream reports unfinished
work no open HTTP request represents — the ComfyUI queued-job case.

- config: `BusyCheckConfig{Endpoint, Fields, Hold}` with `Validate()`
  (endpoint must start with `/`, ≥1 non-empty field when enabled,
  fields/hold require endpoint, hold ≥ 0); wired into the loader
  (`internal/config/model_config.go`, `load.go`)
- `internal/process/busy.go` (new, upstream-faithful): poller started when
  the process becomes ready; probes the endpoint through the process's own
  reverse-proxy handler once a second and on kicks from finished requests;
  `Busy()` = pending probe ∨ busy-now ∨ hold window, expressed as a single
  atomic deadline plus a pending marker so readers never see an idle gap;
  generation counters isolate pollers across restarts; 5 consecutive probe
  failures fall back to idle; hold keeps the model busy N seconds after the
  queue empties
- `process_command.go`: busy state fields; poll starts on ready (before the
  TTL goroutine); TTL skips while `Busy()`; `ServeHTTP` defer kicks the
  poller (a job submission usually queues work right as its request ends)
- `internal/router/base.go`: `busyReporter` interface + `Effects.Busy` +
  a one-second `busyTick` on the router loop (nil channel when no model
  configures a check, so idle configs pay nothing)
- `internal/router/scheduler`: `Scheduler.OnBusyTick` retries the queue;
  `evictsBusy` replaces `conflictsWithInFlight` at both call sites (request
  admission and queue drain) — a busy model defers the swap, the tick
  retries once it reports idle; explicit Unload is unaffected
- docs: schema, example config, ComfyUI guide section ("Do not swap out a
  model that is rendering"), README feature bullet with the known matrix
  limitation (solver preference looks at in-flight only, matching upstream)

### Why

ComfyUI answers `POST /prompt` immediately and renders with no request
open, so a conflicting swap stopped renders mid-job (#1252). This fork runs
ComfyUI behind `comfyui_auto`, so the fix matters here as much as upstream.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- 21 process-level tests (`TestProcessCommand_Busy*`,
  `TestProcessCommand_ParseBusy`): poller tracking, failure release, no
  busyCheck safety, hold semantics, no-hold drop, pending-probe coverage,
  no-idle-gap spin (3000 transitions), stale-generation isolation, and a
  real-hanging-upstream test driving the probe timeout through actual
  network handlers (cleanup ordered to unblock before Close).
- 2 scheduler tests (`TestFIFO_NoSwapWhileBusy`,
  `TestFIFO_BusyDoesNotBlockUnrelatedSwap`): busy eviction defers and the
  tick retries; unrelated swaps unaffected.
- 2 config tests (`TestConfig_ModelBusyCheck[Invalid]`).
- Full `go test -short ./...` green (26 packages); vet clean; gosec 0 on
  linux/darwin/windows; semgrep clean; working-tree gitleaks clean
  (`aidc-scan` gitleaks = upstream-history only, as flagged in batch 2).

### Review fixes (fresh-eyes subagent, all applied)

- **M1**: changelog gaps — batch-4 entries added (this entry), the stale
  "queued for the next port block" bullet corrected (restore/busyCheck/
  #924/disabled all landed), README bullet added.
- **L1**: matrix solver's keepsBusy preference ignores busyCheck state —
  documented in README and guide as a known limitation matching upstream
  behavior; enforcement (evictsBusy) is unaffected.
- **L2**: no test exercised the 2s probe timeout through real network I/O —
  added `TestProcessCommand_BusyCheckProbeTimeoutWithRealUpstream` (hanging
  upstream behind a proxying handler; cleanup unblocks before Close to
  avoid a teardown deadlock — caught and fixed during bring-up).
- **L3**: wall-clock `busyUntil` exposure matches the existing TTL
  behavior; accepted as consistent.

### Notes

- `probeBusy` reuses `httptest.NewRecorder()` in production code (upstream
  shipped it this way); verified safe in a non-test binary — `httptest`'s
  init only registers its flag when `-httptest.serve=` is on argv, and
  `testing` flags register only via `testing.Init()`.
- gosec ledger: G118 gains its second site (busy poller goroutine),
  ledgered with rationale.

---

## 2026-12-20 — Upstream catch-up batch 3: on_unload.restore, disabled models, PR triage

### What

Two feature ports plus one verification:

**PR #1301 — `hooks.on_unload.restore`** (full port, one adaptation):

- config: `HookOnUnload{Restore []string, Delay int}`; loader resolves
  restore names via `RealModelName` (aliases allowed, blanks dropped),
  rejects unknown names and negative delays, defaults Delay to 30 when
  restore is set (internal/config/config.go, load.go, hooks_test.go)
- swaputil: `ReqContextData.NoEvict`, `ErrWouldEvict`,
  `SendError` 409 mapping
- scheduler: `HandlerReq.NoEvict`; FIFO `loadsWithoutEviction` (join
  in-flight swap → serve; queued work present → reject; planner evicts
  nothing and no collision → serve; else reject) — called before `admit`,
  so no-evict requests never queue. Adapted to this fork's `EvictionFor`
  signature (passes `s.inFlight` — the PR predates upstream #1419).
- base router forwards `data.NoEvict` into `HandlerReq`
- server: `warmModel(ctx, modelID, noEvict)` extracted from the preload
  loop (preload keeps the process-state success judgment from #1389);
  `restore.go` restorer: debounced quiet-period timer with generation
  counters, serialized passes, `ProcessStateChangeEvent` subscription,
  bounded warm-ups, 409/timeout/state-based logging; wired in
  `New`/`Shutdown` (nil-safe stop)
- adaptation: upstream's `InferencePausedEvent` trigger and the
  `s.pause.Paused()` guard are omitted — this fork has no pause/resume
  (#1273, scheduled separately); `TestServer_Restore_WaitsForResume`
  dropped accordingly

**PR #738 — disabled models** (upstream PR targets the pre-refactor
`proxy/` architecture; redesigned for internal/router + internal/process):

- config: `ModelConfig.Disabled` (+ default false, schema, example)
- process: `StateDisabled` initial state for disabled configs; `doStart`
  refuses with "model is disabled"; after a refused start the state
  returns to disabled instead of stopped; `ServeHTTP` answers 403
- router: `RunningStatus` excludes disabled processes
- server: `/v1/models` and the ollama listing exclude disabled models;
  `modelStatus` reports `state: "disabled"` + `disabled: true`
  (config-derived fallback, since a disabled process never appears in the
  running snapshot); `unloadLocalModel` returns 403 (aliases included);
  preload and restore skip disabled models with warnings
- UI: models panel hides disabled entries behind the unlisted toggle,
  shows a grey "disabled" tag, drops the Load/Unload button; new
  `.model-tag--disabled` / `.status--disabled` styles
- note: upstream's matrix "solver ignores disabled" is inherent here — a
  disabled process never reaches a runnable state, so it never enters the
  running set the solver plans against

**PR #924 — Open WebUI unload**: verified already ported (POST
`/models/unload`, 19 tests green) — no change.

Deferred to Block 4: PR #1253 busyCheck (881 lines; per-model endpoint
polling to hold busy upstreams, fixes upstream #1252).

### Why

`restore` closes the "my default model never comes back" gap with a
never-displaces guarantee; `disabled` gives per-model kill switches
without config surgery. Both are long-open upstream PRs whose semantics
this fork wants regardless of upstream merge status.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...
    aidc-scan

### Verification

- 5 `TestFIFO_NoEvict_*` (start / reject-on-evict / reject-while-queued /
  serve-ready / join-in-flight), 5 `TestConfig_Hooks*`, 7
  `TestServer_Restore_*` (stop, debounce, failed-start, running skip,
  bounded warm-up, superseded pass, stop-with-server),
  `TestProcessCommand_DisabledModel` (initial state, refused start with
  state restore, 403 serve), `TestServer_DisabledModel_Listings`
  (/v1/models exclusion incl. alias; modelStatus flag+state),
  `_UnloadRefused` (ID + alias, no unload call), `_PreloadSkipped`
  (enabled preloads, disabled skipped without event),
  `TestConfig_DisabledModel` (parse + default).
- Full `go test -short ./...` green; vet clean; gosec clean.

### Review fixes (fresh-eyes subagent, all applied)

- **H1**: the 403 guard lived only in `ProcessCommand.ServeHTTP`, which on
  the dispatch path runs *after* a successful swap — a request for a
  disabled model would first evict loaded siblings, then fail. Fixed with a
  gate in `baseRouter.ServeHTTP` right after `FetchContext` (aliases
  resolved), before any swap machinery; regression test
  `TestBaseRouter_DisabledModelRequestRefused` asserts the sibling stays
  ready and enabled routing still works. The process-level 403 stays as
  defense-in-depth.
- **M2**: `TestServer_Restore_SupersededPassIsSkipped` raced event delivery
  with a 50ms sleep — replaced with a bounded poll on the generation
  counter; `restoreTestServer` now writes `restore.delay` under `r.mu`.
- **M3**: `tailcatExposedModelIDs` advertised disabled models (and their
  aliases) as requestable — skipped now.
- **L4**: `Stop()` returned a disabled process to `StateStopped` — new
  `idleState()` helper used by both the refused-start and Stop paths.
- **L5**: model detail page still rendered an inert Unload button for a
  disabled model — action dropped like the panel.
- **L6**: every config reload seeded a spurious restore pass (the restorer
  subscribed in `New` before the old server's teardown events). The restorer
  is now armed in `StartPreload` — after old-server shutdown on reload —
  with a `restoreArmed` CAS making it idempotent; documented on
  `StartPreload`.

### Notes

- README refreshed in the same batch (fork relationship, port status,
  new features, upstream-PR provenance) — the session's point 5.

---

## 2026-12-20 — Upstream catch-up batch 2: swaputil/server/router fixes + PR shortlist ports

### What

Ten upstream commits and six open upstream PRs ported, adapted where this
fork's architecture differs.

Upstream main commits:

- `swaputil` (#1443, #1438, #1409): multipart rewrites reuse the file
  part's original headers (`mw.CreatePart(fh.Header)` instead of
  `CreateFormFile`); the urlencoded branch clears `r.Form`/`r.PostForm`
  after rewriting so `ExtractModel` re-reads the body;
  `extractContext`'s multipart branch defers `MultipartForm.RemoveAll()`
  plus parsed-field clearing so spooled temp files never leak on failed
  parses (gosec G104 suppressed, ledger updated).
- filters (#1354): new `hasFilterableBody` guard (POST + not a websocket
  upgrade) in both filter middlewares.
- recorders (#1319): `swaputil.IsInformationalStatus` added; `statusRecorder`,
  `responseBodyCopier`, `inflightResponseWriter` forward 1xx without
  recording them; `discardResponseWriter` ignores them. This fork has no
  `deferredUpgradeWriter` (upstream-only), so four writers were covered.
- preload success (#1389): `success := s.local.RunningModels()[modelID] ==
  process.StateReady` replaces the `< 400` status check.
- matrix idle evictions (#1419): `Swapper` interface signatures now take
  `inFlight map[string]int` (`EvictionFor`, `OnSwapStart`); `matrixSwapper`
  caches on (target, running, inFlight); `matrix.Program.Solve` prefers
  sets that keep busy models (`keepsBusy` tie-break before cost); FIFO
  passes `s.inFlight` at all planner call sites; group planner updated.
- credential stripping (#1494): `swaputil.StripAuthHeaders`;
  `models.*.disablePassthroughAuth` and `peers.*.enablePassthroughAuth`
  config keys; the per-model strip is applied in the outbound proxy's
  **Rewrite** hook (converted from `NewSingleHostReverseProxy`'s Director to
  satisfy the semgrep `reverseproxy-director` rule, explicitly copying the
  inbound `X-Forwarded-For` chain + client IP and the `X-Forwarded-Host`,
  `X-Forwarded-Proto` and `Forwarded` headers that Rewrite mode strips);
  the peer path strips in `Peer.ServeHTTP` unless opted in.
- listen URL (#1444): `listenURL()` formats `:8080` as
  `http://localhost:8080`.
- wol-proxy `-broadcast` (#1504): `parseBroadcast` validates an IPv4 target,
  `sendMagicPacket` dials it instead of `net.IPv4bcast`; README updated.

Open PR ports:

- **#1512 `-print-config`**: `runPrintConfig` loads (validating), drops
  macro declarations, then prints `RedactedYAML(path)`. Flag detection uses
  `flag.Visit` so `-print-config ""` still prints. Adaptation: upstream's
  auth-hooks pre-check (`auth.NewHooks(cfg.EffectiveAuth(), …)`) is NOT
  carried — this fork has no auth subsystem; the `MissingAuthFile` test is
  correspondingly skipped. The PR's redaction rewrite is fully carried:
  redact-before-select, longest-match `navigateConfig` (dotted model IDs),
  `idMapPaths` ID-map exemption, word-based `redactCmd`/`cmdWords` shlex
  parsing replacing the regex `cmdSecretPatterns`, `auth` added to
  `envSecretName`.
- **#1463 zlib deflate**: `decompressBody` tries zlib first, falls back to
  raw flate only when the zlib failure is `ErrHeader` and the raw decode
  consumes the whole body; checksum errors surface as `zlib.ErrChecksum`.
- **#1231 wall-clock prompt-rate fallback**: `buildMetrics` fills
  `PromptPerSecond` from wall duration when no backend rate applies and
  outputTokens == 0.
- **#1475 abort grace**: `resolveAbortGrace` (stop timeout → larger of
  `unloadTimeout`/5s default → parentCancelGrace for parent-cancel);
  `doStart` takes `*atomic.Int64`; both abort sites store their timeout.
- **#1496 preload ordering**: `StartPreload()` exported; `New` no longer
  preloads; `startPreload` is idempotent (`preloadMu`/`preloadStarted`),
  refuses after shutdown, and bumps `preloadWg`; `Shutdown` syncs with
  concurrent StartPreload and waits on the WG. `finalizeReload` in
  llama-swap.go orders old.Shutdown → oldStore.Close → new.StartPreload;
  main calls `initialSrv.StartPreload()` after tailcat setup. Adapted to
  this fork's `*store.Store` (upstream uses the sqlite-refactored store).
- **#1050 `make native`** (no `ui` dependency — this fork has no npm step).

### Why

Upstream fixed real correctness bugs (multipart uploads corrupted toward
pickier upstreams, urlencoded re-extract misses, 100-continue swallowing
error statuses, reloads racing preloads onto ports the old server still
holds) and the credential-stripping defaults close a real leak class for
peer meshes. This fork consumes all of it with the same shape as upstream
so future merges stay small.

### Commands

    go build ./... && go vet ./...
    go test -short ./...
    GOOS=linux gosec ./...   # 0 issues; G104 suppression ledgered
    aidc-scan                 # semgrep/gosec clean; gitleaks = upstream-history only

### Verification

- 30+ new tests: `TestReplaceRequestModel_MultipartKeepsFilePartHeaders`,
  `TestReplaceRequestModel/urlencoded…`, multipart temp-file cleanup,
  `TestProxy_ExpectContinueKeepsUpstreamStatus` (3 recorders ×
  expect/no-expect), `TestServer_Preload` (table), `TestFIFO_NoEvict_*` n/a
  (next block), `TestProcessCommand_ResolveAbortGrace`,
  `TestProcessCommand_StopWhileStartingUsesCallerTimeout`,
  `TestProcessCommand_DisablePassthroughAuth`,
  `TestServer_StartPreload_IdempotentAndSkipsAfterShutdown`,
  `TestServer_NewDoesNotAutoPreload`,
  `TestFinalizeReload_*` (incl. the subprocess slow-port reproduction of
  #1495), 11 `TestRunPrintConfig_*`, 6 new redact-path tests, zlib decode
  cases, wall-clock fallback.
- Full `go test -short ./...` green (26 packages); `-run` suites above all
  green; vet clean; gosec 0 on linux/darwin/windows.

### Notes

- Deferred to the next block, with reasons: #1393/#1399 (need the unported
  `internal/server/usage` package), #1424 (needs pause/resume #1273 +
  body-size cap #1249), PRs #1253/#1301/#924/#738 (each is a 250–900 line
  feature; batched into Block 3).
- gitleaks findings in `aidc-scan` are from upstream's fetched history
  (dummy test secrets in upstream commit `0ac22ea` and one newer upstream
  commit); `gitleaks detect --no-git` on the working tree is clean.

---

## 2026-12-20 — Upstream catch-up batch 1: config validation hardening + secret redaction

### What

Ported the config-loader validation cluster and the secret-redaction
improvements from upstream main (commits #1358, #1425, #1447, #1454,
#1457, #1462, #1445, #1446 and open PRs #1459, #1461, #1465), adapted to
this fork's `internal/config` (which additionally enforces proxy/cmd
`${PORT}` coupling — test configs adjusted accordingly).

Loader rejections added (`internal/config/load.go`):

- alias equal to its own model ID (upstream #1358)
- alias that matches another model's ID (upstream #1454; `RealModelName`
  checks IDs first, so such an alias never takes effect)
- group member that is an alias (upstream #1447) or not a defined model
  (upstream #1457) — both top-level `groups` and
  `routing.router.settings.groups`
- negative `timeouts.connect` / `timeouts.tlsHandshake` for models and
  peers (upstream #1462): new `TimeoutsConfig.Validate()` called from the
  model loop and `PeerConfig.UnmarshalYAML`. Go reads a negative
  dialer/TLS-handshake timeout as an already-passed deadline, so every
  upstream dial would fail at once; 0 keeps meaning "disabled".
- non-string model IDs (upstream PR #1461): `macros.go` now errors with
  "model IDs must be strings (quote numeric or boolean IDs)" instead of
  silently dropping unquoted numeric keys like `007:`
- unknown model in `hooks.on_startup.preload` (upstream PR #1459):
  previously silently skipped, `-validate` still printed "config is
  valid" (upstream issue #402)

Behaviour change (`routing.scheduler.settings.fifo.priority`, upstream
#1425): alias keys are resolved to model IDs (the FIFO scheduler looks
priorities up by model ID, so an alias priority was silently ignored),
and listing the same model by ID and alias is now a load error.

Redaction (`internal/config/redact.go`):

- `github_pat_[A-Za-z0-9_]{22,}` pattern added FIRST so an `hf_`/`sk-`
  run inside the token body cannot split the match (upstream #1446)
- `urlUserinfoPassword` regex scrubs `scheme://user:password@host` in any
  scrubbed string; password runs to the last `@` before path/query/
  fragment, matching `net/url` semantics (upstream #1445)
- `A[KS]IA…` (ASIA temporary key IDs) and `AIza…35` (Google API keys)
  patterns added; `scrubTokens` rewritten to collect all pattern matches
  first and redact overlapping/touching spans as one placeholder, so a
  credential containing another token format is redacted whole
  (upstream PR #1465)

### Why

Upstream fixed real foot-guns: silent no-op aliases/priorities, configs
that loaded but broke the group router at startup, negative timeouts
failing every dial, typo'd preload models disappearing without a
warning, and credentials leaking through `-print`-style config dumps.
This fork consumes upstream config validation almost verbatim, so
staying in sync keeps future merges small.

### Commands

    go build ./internal/config/
    go test ./internal/config/ -run 'TestConfig_AliasMustNotEqualOwnModelID|
      TestConfig_AliasConflictsWithModelID|TestConfig_GroupMemberIsNot|
      TestConfig_Routing_FifoPriorityAlias|TestConfig_PreloadIsDefined|
      TestConfig_NegativeTimeoutsRejected|TestConfig_RedactedYAML_RedactsURLPassword|
      TestScrubTokens_URLPasswordEdgeCases|
      TestConfig_RedactedYAML_RedactsGitHubFineGrainedToken|
      TestConfig_RedactedYAML_RedactsGoogleAPIKey|TestConfig_NumericModelID'
    go test ./internal/config/

### Verification

- 11 new tests (12 including the table-driven timeout subtests), all
  ported from upstream's regression tests; each fails on the pre-fix
  behaviour upstream describes (verified upstream-side by their CI; here
  the new validations pass the full `internal/config` suite: 592 tests).
- Full `go test ./internal/config/` green after the ports.

### Notes

- Upstream's test YAMLs use `cmd: echo gemma` + `proxy:`; this fork's
  loader requires `${PORT}` in cmd whenever proxy uses it, so ported
  fixtures use `cmd: serve --port ${PORT}`.
- Docs updates shipped upstream with #1425 (fifo priority alias docs)
  are folded into this fork's config example/KB in the README/docs pass
  at the end of the catch-up.

---

## 2026-10-16 — Playground Images: fix `escapeHtml` ReferenceError in SDAPI settings

### What

`internal/server/ui_dist/js/components/imageInterface.js` called
`escapeHtml()` when rendering the SDAPI settings panel (negative-prompt
textarea) but only imported `{ el, cleanupAll }` from `../dom.js`. Any click
on **Settings** threw

```
imageInterface.js:122 Uncaught ReferenceError: escapeHtml is not defined
    at renderSettings (...)
    at HTMLButtonElement.<anonymous> (...)
```

and `settingsEl.innerHTML` was never assigned, so the grid (steps/cfg/seed/
batch/sampler/scheduler/LoRA controls) stayed empty. Reported on issue #27
(line 117 there — the file has since moved down a few lines).

### Fix

Import the shared helper: `import { el, cleanupAll, escapeHtml } from
"../dom.js";` — the same form the other ported playground interfaces
(`audioInterface.js`, `speechInterface.js`, `rerankInterface.js`) already use.

### Verification

- `node --check` on the module (ESM syntax).
- Static import/export audit of every module under `ui_dist/js/`: names
  imported from relative paths must exist as exports, and any `escape*()`
  call must be imported or locally declared. With the one-line import
  reverted the audit reports exactly one finding
  (`imageInterface.js uses escapeHtml() with no import/declaration`); with the
  fix in place it reports clean.
- `gofmt -l internal/` (clean), `go vet ./internal/server/`,
  `go test ./internal/server/` (ok).

### Notes

The rest of issue #27 (upload an image as input when the model reports edit
capability) is a feature, not part of this fix: `/v1/images/edits` and
`/sdapi/v1/img2img` are already routed by the proxy, so it is a UI-only
follow-up gated on `capabilities.image_to_image`.

---

## 2026-10-16 — oMLX upstream guide and config example

### What / why

User report: with an MLX backend, Activity shows no prompt-processing or
generation speed. Root cause is the backend, not llama-swap: the stock
`mlx-lm server` emits a usage block with token counts only — no
llama-server `timings`, no vLLM `metrics`, no TabbyAPI/oMLX rate fields —
and in streaming mode even the counts only arrive when the client sends
`stream_options: {"include_usage": true}` (verified against mlx-lm
`server.py`: `generate_response`/`completion_usage_response` build usage
from `prompt_tokens`/`completion_tokens`/`cached_tokens` alone; prefill
progress is SSE comment lines). `buildMetrics` has no proxy-side rate
fallback, so both columns read unknown. oMLX (`jundot/omlx`) reports
`usage.prompt_tokens_per_second` (uncached prompt ÷ prefill) and
`usage.generation_tokens_per_second` (completion ÷ generation), which this
fork already parses (upstream #1199, cherry-picked as `783c323`).

User decision: config-level workaround plus an oMLX config entry, no
metrics code change; deployment target is an Apple Silicon Mac.

### Change

- `docs/kb/guides/upstreams/omlx.md` (new): why stock mlx-lm reads unknown,
  oMLX install + one-entry-many-models pattern, what lands in Activity, and
  failure modes (no shell in `cmd` so `~`/brew path needs absolutes,
  alias routing, whole-process swapping, admin UI via `/upstream/`).
- `docs/config.example.yaml`: oMLX example model after the vLLM-omni one —
  `omlx serve --model-dir <abs> --port ${PORT}` with `aliases` for sibling
  model directories (requested names pass through unchanged when
  `useModelName` is unset, so oMLX resolves them itself; verified in
  `internal/server/filters.go`).

Facts verified against oMLX source (`omlx/server.py` @ main): `GET /health`
exists (503 while preloading → default `checkEndpoint` works);
`--model-dir`/`--host`/`--port` CLI flags; usage timing fields in every
non-streaming response, and in streams behind
`stream_options.include_usage` — llama-swap injects that flag automatically
for Anthropic `/v1/messages` (`internal/apiconv/anthropic_req.go`) and
Ollama (`internal/ollama/translate.go`) clients. `cmd` runs via
`exec.CommandContext` with no shell
(`internal/process/process_command.go`), so the example and guide use
absolute paths.

### Verification

- `go test ./internal/docagent/ -run TestKB` — 28 passed (frontmatter and
  `config_keys` validation of the new article).
- `go test ./internal/config/ -run "Example|Schema"` —
  `TestConfig_ExampleMatchesSchema` passes (new example entry validates
  against `config-schema.json`).
- `go build ./...` — clean (docs are go:embed'ed).

### Notes

- The deeper fix — proxy-side TTFT measurement in `responseBodyCopier` with
  wall-clock rate derivation in `buildMetrics` for backends that report no
  rates (sousekd's fork ships this as "stream rate estimation") — was
  proposed and declined for now; revisit if stock mlx-lm must stay.
- Headless Chromium installed for JS-rendered doc fetching
  (`~/.local/bin/chromium`, Chrome for Testing 155 arm64) per user request;
  `/opt/toolchains` is read-only so it lives under `~/.local/share`.

---

## 2026-10-13 — Video generation API + model-filtered stats fix (PRs #991, #1147)

### What / why

Two open upstream PRs pulled ahead of merge, per user decision: #1147
(store stats counting bug — we had the bug) and #991 (video generation
API — Go + a vanilla UI port).

### #1147 (fix, commit 8fc8591)

`ActivityStats` used `COALESCE(MAX(id),0)` for `TotalRequests` so the
all-time total survives pruning — but activity ids are global, so with a
`?model=` filter MAX(id) counts interleaved rows from other models.
Model-filtered queries now use `COUNT(*)`. The pre-existing prune test's
`modelStats.TotalRequests == 5` assertion encoded the bug (upstream's PR
flips it to 2); corrected. Regression test covers interleaved rows and
the unfiltered MAX(id) path.

### #991 (feature)

Go: `/v1/videos` + `/v1/videos/sync` POST routes (form/multipart —
llama-swap reads only the model field, everything else passes through);
`/v1/videos/{id}` + `/v1/videos/{id}/content` GET and `{id}` DELETE
dispatched via the required `?model=` query param; `modelInQuery` (GET +
DELETE) in swaputil with the query kept in sync on JSON-body model
rewrites; video capability mappings; vLLM-omni example model. Ported
tests: route dispatch (multipart/query/delete), profile+selector DELETE
rewrites, swaputil ReplaceRequestModel cases (query-delete,
json-with-query), caps table cases.
Vanilla UI: `api/video.js` (form builder with advanced-JSON extension
fields, async poll loop with abort + timeout), Video tab (model picker
matching the video caps, async/sync, reference image, size/seconds/fps/
negative/advanced, live job cards, in-browser playback, delete).
Selftest +3 (form builder, poll loop with mocked fetch, terminal
statuses) → 173/173.

### Verification

- E2E against a fake vLLM-omni backend: async create → poll → completed →
  blob playback in the browser; sync mode returns video bytes; DELETE
  removes the job; `/v1/models` reports the video capabilities; picker
  shows the model as fitting the Video tab. No page errors.
- Full short suite green (26 pkgs); gosec 0 ×3; aidc-scan --all clean;
  gofmt clean.

## 2026-10-13 — Tailcat subsystem port (upstream #1074 → #1183)

### What / why

The last intentionally-skipped subsystem, pulled in by user decision.
Tailcat is llama-swap's private connectivity layer (Tailscale-derived, no
account/control plane): serve llama-swap over an encrypted virtual TCP
port 80, and route peers through connection tokens.

### Approach

The whole series is post-baseline, so instead of replaying five commits,
the final upstream state was snapshotted and integrated:

- Copied: `internal/tailcat/{transport,transport_test}.go`,
  `internal/config/{tailcat,tailcat_test}.go`,
  `internal/server/tailcat_test.go`, KB guide, `peer.go`/`peer_test.go`
  (verified free of fork-specific content first).
- Hand-merged: `llama-swap.go` (flag, configure/load key, listener
  lifecycle incl. reload-address handoff and shutdown close),
  `server.go` (tailcatAddress field + accessors, request context key,
  `/api/tailcat` route), `apigroup.go` (handleAPITailcat +
  tailcatExposedModelIDs), `api.go` (/v1/models filters to exposed IDs for
  tailcat-marked requests), `metrics.go` (authenticated source preferred
  over xff/ip), `redact.go` (`tailcat://` proxy scrubbing),
  `load.go` (validateTailcatConfig call), config-schema + example config.
- Ported onto this fork's store API: `ActivityFilter.SrcPrefix` with the
  upstream bounded-range literal prefix match + `idx_activity_src_created_id`
  migration (00005); upstream's sqlite-package test adapted.
- gosec hardening on imported code (fork bar: zero): explicit `_ =` on
  fatal-path/cleanup calls, encode error checked, one ledgered G304
  marker (operator key path); ledger 93 → 94 (G304 ×11).
- Vanilla UI: `/tailcat` page (token reveal/copy, peer-config YAML copy,
  tc:-filtered ActivityTable), `tailcatPeerConfig.js` util (direct port),
  `getTailcatStatus` + `srcPrefix` on `getActivity`/ActivityTable, nav
  entry. +2 selftests (yamlQuote, peerConfigYaml).

### Verification

- Full short suite green (26 ok packages incl. internal/tailcat's
  in-memory transport tests); server policy tests (22) + config validation
  green; gosec 0 ×3; aidc-scan --all clean (gitleaks fine with the
  placeholder nodekey in the example config).
- Browser: `/api/tailcat` answers `{"enabled":false,…}`; the Tailcat page
  renders the not-enabled notice; selftest 170/170.
- NOT verified live: an actual `-listen-tailcat` boot needs the `tailcat`
  CLI (key generation) and relay reachability, neither available in this
  container. First real deployment should smoke: boot with a generated
  key, connect a client, check `tc:` activity rows appear.

### Post-review fixes (fresh-eyes review catch)

- **H1** reload bricked the listener: the fork's reload path missed
  upstream's `configureTailcatListener(&newCfg, *flagListenTailcat)` call,
  so after any reload `TailcatEnabled()` was false and ServeTailcatHTTP
  404'd everything. Added (also restores reload-time policy validation).
- **M1** the schema merge had wholesale-replaced the peers block, dropping
  the fork-only `setParamsByMatch` from peer filters — restored (peer
  filters keep setParams/stripParams/setParamsByMatch + the new
  tailcatKey).
- **M2** the page leaked an ActivityTable per Reveal/Hide re-render —
  tables are now destroyed on re-render and page destroy.
- **M3** Copy buttons now use the UI's clipboard fallback
  (textarea + execCommand) for plain-HTTP origins, with failure feedback.

## 2026-10-13 — Capture dialog: section collapse state survives re-renders

### What / why

User report: clicking the response section's Chat/Pretty/Raw tabs expanded
the (collapsed) Request sections. Cause: every tab click re-renders the
whole dialog from a template with hardcoded `<details open>`, wiping manual
collapses. Same applied to Copy clicks and the parts collapse/expand
controls.

### Change

`captureDialog.js`: sections carry `data-section` names; `sectionAttr()`
renders `open` unless the user collapsed that section; a `toggle` listener
records each section's state into `state.sectionOpen`; `open()` resets the
map per capture (fresh captures start expanded, matching the parts-view
convention). Note: the `toggle` event is queued as a task, so a collapse
and a re-render in the same tick would race — not reachable by real users
(clicks are separate tasks), and the selftest awaits the toggle first.

### Verification

- Selftest +1 (`collapsed sections stay collapsed across tab switches`) →
  **168/168**. First version failed for the right reason: `await` inside a
  non-async test callback broke the module (SyntaxError → "Running…"
  forever); fixed by making the callback async and letting the queued
  toggle run (`setTimeout 10ms`) before the tab click.
- Playwright E2E of the exact report: collapse Request Body in a live
  dialog, click response Raw → Pretty → Chat — Request Body stays collapsed
  through all three, Response Body stays open, no page errors.
- `go test -short ./...` 1991/32 ok; aidc-scan --all clean.

## 2026-10-13 — Hand-merge batch 5: voices override + gopsutil panic fix

### What / why

Upstream catch-up after the full-drain audit: the one new feature commit
(#1225) and the one missed fix (#1180).

### Picks and resolutions

- `163fd1d` #1225 (`capabilities.voices`): model_config/server/tests
  applied clean; schema conflict was both-additive (our #915 fields +
  their `voices` — one missing `},` from the splice fixed); KB section
  taken from theirs; Svelte file dropped and its substance ported: the
  speech tab's `(refresh)` dropdown pseudo-entry removed (a dedicated
  refresh button already existed upstream and here).
- `a2bf16e` #1180 (gopsutil panic): their go.mod hunks carried the tailcat
  dependency, so the conflict was resolved by hand — keep our go.mod, add
  only the `replace gopsutil => hsdfat/gopsutil v4.26.9-0.20260925…`
  directive, `go mod tidy` regenerates go.sum for our dependency set.

### Verification

- `go test -short ./...` → 1991/32 ok; selftest 167/167; gosec 0 ×3;
  aidc-scan --all clean.
- E2E (after remembering to rebuild the binary): config with
  `capabilities.voices: [alloy, echo, fable]` →
  `GET /v1/audio/voices?model=tts` answers `{"model":"tts","voices":[…]}`
  from config and the log confirms the model never started. (The first
  smoke hung: the running binary predated the pick — rebuild before smoke
  tests.)

## 2026-10-12 — Capture viewer: split reasoning/content blocks for buffered responses

### What / why

User request: the response section of the Activity capture viewer should
show a clear reasoning block and content block "just like we have parts in
request". Streamed responses already had that (the SSE Chat tab); buffered
JSON chat completions only had Pretty/Raw, burying `reasoning_content`
inside the JSON.

### Change (vanilla UI only, kept simple)

`internal/server/ui_dist/js/components/captureDialog.js`:

- `parseChatJson(text)` — extracts `choices[0].message` (or `.delta`) into
  the same `{reasoning, content}` shape `parseSSEChat` produces; accepts the
  `reasoning` alias, flattens multimodal content arrays via `contentText`,
  returns null for non-chat JSON or empty messages.
- `responseChatHTML(chat, labels)` — renders one collapsible part-style
  block per field (role chip, field label, char/word/≈token estimate),
  reusing the request parts CSS; reasoning keeps the tinted
  `capture-pre-reasoning` style; empty fields are skipped; empty chat
  renders `(empty)`.
- Dialog wiring: the Chat tab is offered for any chat-shaped response
  (SSE or buffered JSON), `defaultRespTab` lands chat-shaped JSON on Chat,
  and the chat-tab Copy concatenates reasoning + content for both kinds.
  The old SSE-only inline chat markup is gone (one shared renderer).

### Verification

- Selftest +6 (parseChatJson ×4: split, alias+multimodal, null cases,
  content-only; responseChatHTML ×2: blocks/labels/stats, empty handling)
  → **163/163**.
- Browser E2E with a fake upstream returning
  `{"choices":[{"message":{"reasoning_content":"…","content":"…"}}]}`:
  opening the capture from the Activity page lands on Chat with both
  blocks, correct labels (`choices[0].message.reasoning_content`),
  stats visible, no page errors.
- `go test -short ./...` green; aidc-scan --all clean.

## 2026-10-12 — Hand-merge batch 4: loading progress (#1212 / d3ab665)

### What / why

The last queue item: upstreams can report their own startup progress by
answering the not-yet-ready health check with
`{"progress": 0.42, "message": "…"}`. Per user instruction the vanilla-UI
port was kept deliberately simple.

### Picks and resolutions

The entire Go side applied clean (loading_progress.go + 202-line tests,
process_command health-check parsing, `ProcessLoadingEvent` wiring that
re-sends `modelStatus` per progress tick, apigroup fields, schema, docs);
the five `ui/src` files were skipped — this repo has no Svelte UI.
Vanilla port:

- `loadingPercent`/`loadingMessage` helpers in `util/modelUtils.js`
  (shared): percent floors and clamps so a load never shows 100% while
  starting; both helpers only fire in the `starting` state.
- models table State cell: percent beside the state, truncated message
  line, and a thin decorative bar inside the cell (a `<tr>` cannot host a
  row-wide absolutely-positioned bar — invalid HTML; upstream's row-edge
  bar is a Svelte-shell nicety). Progress updates arrive as modelStatus
  SSE events, so no client ticking.
- model detail header: percent + message beside the status badge.
- Five CSS rules reusing theme tokens; no new components, stores, or
  timers.

### Verification

- E2E with a fake upstream serving `503 {"progress":0.5,"message":
  "loading tensors"}` on its health endpoint: the `modelStatus` SSE
  stream shows `stopped → starting` with `"loadingProgress":0.5,
  "loadingMessage":"loading tensors"` → `stopped` (fixture never goes
  ready). Browser selftest **156/156** (+4: helper edge cases, render,
  update-on-store).
- `go test -short ./...` green, gosec 0 ×3 GOOS; aidc-scan --all clean
  after one inline nosemgrep marker on the new test fixture write
  (documented FP category).

## 2026-10-12 — Hand-merge batch 3: multi-stream logging (#1172 / bbdb55d)

### What / why

The logging rework the earlier batches deferred: log data leaves
`/api/events` for its own SSE endpoint, the server carries one
`logmon.Group`, and configs gain `logToStdout` stream selection.

### Resolutions

- `router/matrix.go` + `llama-swap.go` (logmon.Group wiring) applied clean;
  matrix.go needed the predicted `proxylog` → `logs.ProxyLogs` fix in the
  orphan-synthesis logging.
- `server.go`: one conflict on the `New()` signature — kept upstream's
  `logs *logmon.Group` with our concrete `*store.Store` parameter; six
  fork-side `s.{proxylog,upstreamlog,muxlog}` references renamed to
  `s.logs.*` (anthropic.go, apigroup.go).
- `log.go`: kept the error-handling convention + nosemgrep marker on the
  combined-history write. `server_test.go`/`translate_test.go` helpers:
  upstream's `logmon.NewGroup(io.Discard, true, true, true)` with our
  `store.New`.
- README conflicts: the recurring upstream-content-vs-fork-notice class —
  kept ours both times. KB doc: took upstream's updated date.
- Svelte stores (`logs.ts`/`logs.test.ts`) came along dead; the vanilla
  adaptation is in `api.js`: a second EventSource
  (`/api/events/logs?stream=proxy&stream=upstream`) with its own backoff,
  the same message envelope, and the `logData` case removed from the main
  `/api/events` handler; log-store resets moved into the log stream's
  onopen so replayed history is never cleared by the other stream.

### Test restore + race fix

The three `TestServer_APILogEvents_*` tests + `serveLogEvents` helper
trimmed during the #1215 port arrived with this commit and applied clean,
as predicted. `TestServer_APILogEvents_NoHistory` flaked under package
load: monitor delivery is asynchronous (`Write` → buffered channel →
publish goroutine), so a write made before subscribing could still be
published after it and arrive as a live event, defeating the no-history
assertion. Fixed deterministically: a probe subscriber drains the history
write's broadcast before the handler subscribes.

### Verification

- `go test -short ./...` → 1968 passed, 32 packages; `APILogEvents` ×6
  consecutive runs green; browser selftest 152/152.
- Runtime smoke: `/api/events/logs?stream=proxy` serves SSE with history;
  a 5s `/api/events` sample carries zero `logData`; `/logs/stream/proxy`
  tails; the vanilla logs page renders history live with no page errors
  (playwright against a rebuilt binary).
- gosec 0 ×3 GOOS; aidc-scan --all clean (semgrep/gitleaks/gosec/shellcheck).

## 2026-10-12 — Hand-merge batch 2: vllm-wrapper build, sm_70 docker, auto:orphans

### What / why

Second hand-merge set (user approved all resolutions incl. adopting
upstream's `build-image.sh` wholesale for the sm_70 pick).

### Picks and resolutions

- `c2c5106` (upstream `e054c90` #1156, vllm-wrapper untagged build) —
  `lib-release.sh` (new) + installer fixes applied clean; the kubeswap
  build stage in `runtime.Dockerfile` dropped (subsystem absent).
- `2575683` (upstream `0ac43bb` #1187, sm_70 for V100) — `build-image.sh`
  taken wholesale from upstream (supersedes our drifted copy; two-image
  CUDA 12/13 layout, per-platform arch tables); README GPU-support section
  taken from upstream to match; `base-cuda.Dockerfile` applied clean.
- `6e5df33` (upstream `bea6428` #1026, auto:orphans) — our `+undefined`
  port and upstream's `auto:orphans` turned out to be the same design at
  different vintages; adopted upstream's wholesale (shared `buildModelSet`
  root, `SynthesizedOrphans()`, orphanModes). `program.go` verified free of
  fork-specific content beyond the old implementation before taking theirs.
  `router/matrix.go` hand-merged (upstream's version uses the #1172-era
  `logmon.Group` API we don't have — kept our wiring, adopted their
  messages/names). Schema description and KB doc taken from upstream, minus
  the kubeswap Helm paragraph. Legacy `matrix_undefined_test.go` and
  `program_undefined_test.go` deleted — upstream's `*_orphans_test.go`
  files cover the same cases plus YAML/reference-validation. **Breaking**:
  `+undefined` in configs must be renamed to `+auto:orphans`.

### Security cleanup (aidc-scan --all surfaced)

Whole-repo semgrep now zero: inline markers with reasons on the #1213
wol-proxy confirm/loading writes and form (django-no-csrf-token misfire on
a static non-Django page), the capcompat httptest fixture writes, and the
agentTools warning; `docs/semgrep-suppressions.md` updated with the new
sites/categories. Note: markers must carry the exact reported rule id and
sit on the finding's start line — two earlier attempts with a guessed rule
id and off-line placement did not suppress.

### Verification

- `go test -short ./...` → 1942 passed, 32 packages, zero failures.
- gosec 0 ×3 GOOS; aidc-scan and `--all`: semgrep 0 findings repo-wide,
  gitleaks/gosec/shellcheck clean; schema valid JSON; `bash -n` +
  shellcheck clean on the docker scripts.

### Post-review fixes (fresh-eyes review catch)

- **H1** — the wholesale `build-image.sh` adoption was incomplete: it builds
  `-f rootless.Dockerfile` (absent here), probes via upstream's `run.sh`
  entrypoint (absent), and our fork-diverged `runtime.Dockerfile` still
  used a `repo-docs` build context the script never passes. Completed the
  adoption: `rootless.Dockerfile` and `run.sh` extracted from upstream
  `0ac43bb`; `runtime.Dockerfile` taken wholesale from upstream too, minus
  the kubeswap build stage and binary COPY (consistent with #1156's drop).
  Cross-checked every `SCRIPT_DIR` file reference, `-f` Dockerfile, and
  build-arg/FROM-stage pairing — all resolve. (No docker daemon in this
  container, so verification is structural, not a real build.)
- **M2** — README still advertised the `+undefined` matrix reference;
  updated to `+auto:orphans` with a rename note.
- **M3** — semgrep ledger gained the `unsafe-formatstring` entry and a note
  that ui_dist markers are covered by the inventory grep.
- **M4** — `gofmt -w cmd/wol-proxy/wol-proxy.go` (marker edit had dedented
  a block).

## 2026-10-12 — Hand-merge batch 1: content-type autofill, browser headers, decision models

### What / why

Second set of hand-merged upstream picks (user-approved resolutions): each
had exactly one small manual resolution.

### Picks and resolutions

- `0ab9b16` (upstream `486376e` #1194, content-type middleware) —
  `contenttype.go` + tests applied clean; the model-chain wiring applied
  clean (`modelMWs` gets `createContentTypeMiddleware()` right after auth).
  The conflict was entirely upstream's Tailcat-context code (subsystem this
  fork doesn't carry) — dropped. Fork extension per user call: the
  middleware also runs first in `translatedDispatch`, so Anthropic
  `/v1/messages` and the Ollama routes tolerate missing content-type too;
  covered by `TestServer_AnthropicMessages_MissingContentTypeTolerated`.
- `ce84b20` (upstream `d34ddb2` #1215, strip browser headers) — feature
  (`router/peer.go`, `swaputil/cors.go`) and its tests applied clean. The
  conflicting `apigroup_test.go` hunk was #1172's log-stream tests riding
  along in upstream's context (`serveLogEvents` helper + three
  `APILogEvents` tests + a logData assertion) — trimmed per user decision;
  they return when #1172 lands. One now-unused import (`bytes`) removed.
- `69e162b` (upstream `b51dde4` #1220, decision models) — additive splice
  knot in `model_config.go`: kept both our #915 reasoning config and their
  `validOutModalities` (+`decisions`), each with its own braces; schema
  enum extended (`video`, `decisions` — valid per the merged Go maps); KB
  doc tags merged. clef detection fixtures + capcompat changes applied
  clean.

### Verification

- `go test -short ./...` → 1926 passed, 32 packages, zero failures.
- gosec 0 ×3 GOOS; aidc-scan clean; gofmt clean; schema valid JSON.

## 2026-10-12 — perf GPU-collector restart loop (#1196 / 5dd7f88)

First of the hand-merge batch. Only one hunk conflicted: our G104-motivated
`_ = cmd.Wait()` vs upstream's error-logging variant. Took upstream's
(their fix, user decision) — it checks the error, so gosec stays at zero
and collector exits are no longer silently discarded. Everything else
(monitor.go restart loop + 266 lines of tests) applied clean.

### Post-port test-stability work

The new tests flaked, then failed deterministically in multi-test runs
(`TestStart_GpuRestartWaitResetsAfterStats`: timed out waiting for
collector 6; `-count=5` failed iterations 1,3,4,5 while 2 passed in 0.00s).
Root cause — an upstream test race, not load: `fakeGpuCollector.wait`
returned instantly, so the restart loop cycled all six fake collectors
faster than the test goroutine drained; the monitor's publish is
non-blocking (buffer 1, drop on full), so the single stat the test awaited
could be dropped. Fixes:

- `fakeGpuCollector.wait` now waits 1ms via `waitOrDone` (or aborts on
  ctx) — paces the loop, keeps wait-history semantics, total test time
  still trivial.
- Wait deadlines in the new tests carry load headroom (10s vs upstream's
  2s); comments note the pacing fix — not the deadline — is what cured
  the flakes.

### Verification

- `go test ./internal/perf/` 68 ok; `-count=10` of the flaky test 10/10;
  the previously-failing pairs (`perf`+`process`, parallel and `-p 1`) green.
- `go test -short ./...` ×3 consecutive: 1901 passed, 32 packages, zero
  failures.
- gosec 0 ×3 GOOS; aidc-scan clean; gofmt clean.

## 2026-10-12 — UI-only-conflict upstream picks (GB10, uptime, /audiocpp)

### What / why

Second batch of the upstream survey: the three commits whose cherry-pick
conflicts were only in the deleted Svelte UI (`ui/src/**`) or in vanilla
files rename-matched against Svelte originals. Resolution per user
decision: `git rm` the Svelte side, keep our vanilla versions, and port the
user-visible changes to the vanilla UI by hand.

### Picks and resolutions

- `e2f4e43` (upstream `ccccb20` #1163) — GB10/DGX Spark hw detection.
  All Go applied clean; only `ui/src/{types.ts,Hardware.svelte}` conflicted
  (deleted here). No UI port needed: the vanilla Hardware page renders
  whatever `/api/hardware` reports.
- `3351168` (upstream `85a109b` #1173) — uptime. Conflicts were
  rename-detected matches of our ported vanilla files (`format.js`) plus
  missing Svelte files; kept ours, dropped theirs. Follow-up commit
  `b3da3a3` ports the UI half: `formatUptime` (42s / 5m 12s / 2h 5m / 3d 4h),
  live-ticking uptime cell in the models State column (1s in-place update
  from server `uptimeMs`, no list re-render so focus/scroll survive), and an
  Uptime/ready-since row on the model Details tab. Sidebar resize and
  middle-truncate IDs were judged Svelte-shell specifics without a vanilla
  equivalent and skipped.
- `c3f4323` (upstream `fd49827` #1223) — `/audiocpp/` endpoint. Server side
  applied clean; README conflict resolved onto the fork notice (added a
  pointer that post-baseline adopted features live in the CHANGELOG), and
  upstream's one-line `modelUtils` change ported to both vanilla
  `modelServerPath` copies so `audiocpp_auto`'s open-model link targets
  `/audiocpp/`.

### Security

gosec flagged G710 on `audiocpp.go`'s redirect — same fixed-prefix
same-origin pattern already ledgered for comfyui.go. Suppressed at the line
with the same reasoning; ledger updated (G710 ×2 → ×3, total 92 → 93).

### Post-review fixes (fresh-eyes review catch)

- Hardware page is field-list driven, not data-driven: ported the #1163
  Svelte page changes — `systemLabel` Device row (vendor/model/family) in
  the System card + text summary, and `powerLabel` falling back to
  `nominal_power_watts` ("W (nominal SoC)"). The initial "needs no UI
  change" claim was wrong; docs corrected.
- Uptime anchored per `uptimeMs` value (first instant seen) instead of per
  render: an unrelated re-render (search keystroke, profile switch) no
  longer resets the displayed age; a new SSE value re-anchors. Selftest
  covers anchor persistence + re-anchoring.
- Ported #1173's interrupted-turn semantics to the vanilla chat: aborted
  turns keep a "Cancelled" label + Retry instead of a bare empty bubble,
  failed turns mark `interrupted: "error"` (error text unchanged), retry
  title switches to "Retry". Docs-agent variant intentionally not ported.
- Ledger: G204 section header recounted (7 → 8 internal sites; notes the
  two `cmd/vllm-wrapper` markers outside the audit test's scope). The
  summary line the audit test enforces was already correct.

### Verification

- `go test -short ./...` → 1892 tests, 32 packages, zero failures
  (includes upstream's new audiocpp/uptime/hw tests).
- gosec ×3 GOOS → 0 findings; aidc-scan clean (semgrep/gitleaks/gosec).
- Browser selftest via playwright headless chromium against a rebuilt
  binary: **151/151** (+5: formatUptime, uptime cell ×3, audiocpp link).
  Note for future sessions: `fuser -k 8765/tcp` via the wrapper did not
  kill the old server — the stale binary kept serving and hid the new
  selftest; `kill <pid>` + restart resolved it. Chromium needs the apt
  lib set from the 2026-09-26 log (playwright module reinstalled too).
- Runtime smoke: `/audiocpp/` without the model → 404 (expected); `/health`
  200.

## 2026-10-12 — Upstream clean cherry-pick batch (8 commits, zero hand merges)

### What / why

Follow-up to the upstream survey: of the 72 unmerged upstream commits, 8
applied with `git cherry-pick -x` without a single conflict, build clean,
and pass the full suite — taken as-is before tackling the ones that need
hand merges. Tested first in a throwaway worktree (`git worktree add`) so
the real tree was never at risk.

### Picked (upstream order)

- `aa8031f` #1157 — docker/unified audio.cpp: download + mp3 support
- `a6f3b09` #1182 — docker/unified audio.cpp: static eSpeak-ng + phoneme data
- `7e18554` #1189 — ComfyUI `concurrencyLimit` floor 50 → 999 (internal/config)
- `45b78e2` #1197 — `/v1/systemone` added to POST-JSON model routes
- `9db37d0` #1198 — capcompat `defaultProber` fallback (replaces `vllmProber`)
- `783c323` #1199 — oMLX token-per-second usage fields into activity metrics
- `d60d084` #1205 — per-model `disableKeepAlives` (stream-then-POST EOF fix)
- `8db9566` #1213 — wol-proxy `-require-confirm` + wake progress UI

Conflict-checked and deferred for hand merges (next batch): `e054c90`
(vllm-wrapper untagged build), `bbdb55d` (multi-stream logging), `ccccb20`
(DGX Spark GB10), `85a109b` (model uptime), `a2bf16e` (gopsutil panic fix —
go.sum context), `0ac43bb` (sm_70 V100), `486376e` (content-type autofill),
`5dd7f88` (perf collector restart loop), `d3ab665` (loading progress),
`d34ddb2` (strip browser headers), `b51dde4` (decision models), `fd49827`
(/audiocpp), `bea6428` (matrix `auto:orphans`).

### Verification

- Worktree dry-run: all 8 cherry-picks clean, `go build ./...` clean,
  gofmt clean; touched packages (`config`, `capcompat`, `server`, `process`,
  `cmd/wol-proxy`) `ok` — note the two #1205 process tests SKIP unless
  `build/simple-responder` exists (`go build -o build/simple-responder
  ./cmd/simple-responder`); they were executed after building it.
- Real branch: `go test -short ./...` → 25 packages ok, zero failures.
- `gosec` ×3 GOOS (linux/darwin/windows) → 0 findings.
- `aidc-scan` → clean after adding one `.gitleaksignore` fingerprint: the
  known tailcat-playground placeholder (`nodekey:012345…`, reviewed FP) got
  re-attributed by gitleaks to its duplicate-lineage commit `f1d38508`
  (same change as the already-listed `a41af15d`); both copies now listed,
  matching the ledger's per-commit convention.

### Post-review fix (fresh-eyes review catch)

Upstream's #1205 census test counted every non-`/health` upstream
connection; this fork's one-time `GET /props` reasoning probe (PR #915
port) opened an extra connection, failing
`TestProcessCommand_DisableKeepAlives/disableKeepAlives_opens_one_per_request`
(4 vs want 3). The test handler now serves `/props` as JSON and keeps it
out of the census — the only hand edit on top of the clean picks.

## 2026-10-12 — KB guide: using Opik with llama-swap

### Goal

Evaluate whether [Opik](https://github.com/comet-ml/opik) (open-source LLM
observability / evaluation platform) can be supported, and document the
zero-code integration path chosen: llama-swap already serves the
OpenAI-compatible `/v1` endpoint that Opik's model-facing features require.

### Research findings (drove the design of the guide)

- Opik is a full platform (tracing, datasets, experiments, LLM-as-a-judge,
  prompt management) — embedding it in llama-swap or reimplementing it would
  be a second product, out of scope for a lightweight proxy.
- Opik never talks to model servers except through OpenAI-compatible APIs.
  Two configuration-only integration points exist:
  1. **AI Providers** (Workspace Settings → "vLLM / Custom provider"):
     any base URL ending in `/v1`, optional static API key, model list,
     "Discover models" fetches `/v1/models`. Used by the Prompt Playground
     and Online Evaluation rules.
  2. **Python SDK judge metrics** via LiteLLM: `OPENAI_BASE_URL` +
     `OPENAI_API_KEY` env vars and the `openai/<model-id>` model prefix.

### Change

- New file `docs/kb/guides/api-integration/opik.md` following the KB
  frontmatter contract (`category: guides`, `config_keys: [apiKeys,
  hooks.on_startup.preload]`, both verified against `config-schema.json`).
  Covers both integration points, the Docker networking failure mode
  (`172.17.0.1`/`host.docker.internal` instead of `localhost`), cold-start
  latency on first judge call (points at preloading), model-id matching, and
  why no CORS setup is needed (all calls are server-side).
- No code, config-schema, or UI changes.

### Verification

- `go test ./internal/docagent/ -run TestKB` — frontmatter + cross-reference
  validation passes for the new article (one iteration: `config_keys` entry
  `hooks.onStartup.preload` had to be corrected to the schema's snake_case
  `hooks.on_startup.preload`).
- `go test -short ./...` — all green; `gofmt -l .` — clean; `aidc-scan` —
  clean (semgrep, gitleaks).

## 2026-09-26 — UI upgrades (models/search, capability pickers, stats split, log concerns) and upstream-review fixes (hw + perf)

### Addendum (same day): GPU telemetry saw-tooth fix

Live diagnosis on dumbo (`/api/performance`): while generating
(util 94–98%), `temp_c`/`vram_temp_c`/`fan`/`power_draw_w` hit 0 in
roughly every other 5s sample — e.g. `temp 70, power 261 → all 0 → temp
70, power 260` — while `gpu_util_pct`/`mem_used_mb` stayed healthy. Root
cause: the healthy numbers come from DRM fdinfo (`/proc`, never touches
the device), while hwmon passes fail entirely when the xe card is
runtime-suspended mid-wake; `poll()` published the zeroed sample as-is.
Fix in `internal/perf/monitor_sysfs.go`: `readHwmon` returns success and
retries once after 100ms (the first read kick-starts the resume),
last-known values are carried forward for up to `telemetryHold` (30s,
power only while active), and `lastHwmonAt` advances only on success so a
failed pass is retried next tick. Tests: `TestSysfs_HwmonThrottledWhileActive`
reworked to prove carried values vs re-read (sensor value changed under
the throttle window), plus `TestSysfs_HwmonFailureCarriesLastKnown` and
`TestSysfs_TelemetryHoldExpiry`. Deploying the fix requires rebuilding and
restarting the binary on the affected host.

### Goal

Four UI requests plus a review pass over two upstream PRs (#1158 hardware
detection, #1159 sysfs GPU stats) that carry this fork's code: apply
everything the bot reviewers found that is real in our tree.

### UI changes (all in `internal/server/ui_dist/`, hand-authored)

- **Models dashboard** (`js/components/modelsPanel.js`, `css/app.css`):
  descriptions render collapsed (single line, ellipsis) behind a chevron
  button; expanded state lives in a per-panel `Set` so the SSE-driven
  re-renders (one per modelStatus event) don't collapse it again. A filter
  box under the header matches id/name/alias/description case-insensitively;
  peer groups whose name matches show all their models; Profiles/Selectors
  cards hide while filtering; empty state names the query.
- **Playground pickers** (`js/components/modelSelector.js`): tabs that pass
  a capability `match` (image/audio/speech/rerank) now start with
  `fitsOnly = true` — the dropdown lists only capable models, with a footer
  toggle "Show all models (N hidden)" / "Show fitting models only". Empty
  state says "No models fit this tab" when appropriate.
- **Stats page** (`js/pages/stats.js`): two tables — Active Models (ids from
  `/v1/models` incl. `meta.llamaswap.aliases`, unioned with the SSE models
  store so unlisted models count) and Inactive Models (usage history for
  removed/renamed models). Shared sort state across both headers; inactive
  table hides when empty; SSE modelStatus triggers a local recompute (the
  `/v1/models` listing is fetched once, guarded by a `loaded` flag so the
  subscribe-time immediate fire doesn't race the boot render).
- **Log panels** (`js/components/logPanel.js`): persistent `concerns` toggle
  filtering lines via a combined regex — bracketed levels, severity words,
  and `" 4xx "/" 5xx "` access-log statuses; composes with the text regex.

### Review-driven fixes from upstream PRs #1158 / #1159

Both PRs contain code that already lives in this fork; the Greptile/CodeRaby
findings were verified line-by-line against our copies and the real ones
fixed:

- `internal/perf/monitor_sysfs.go` — (P1) fdinfo records without
  `drm-pdev` matched every GPU: now attributed via the render node's sysfs
  device link (cached per node), and skipped on multi-GPU hosts
  (`ambiguous` flag set by discovery) when unresolvable. (P1) duplicated
  fds sharing a `drm-client-id` double-counted VRAM: count once per client
  per poll. (P2) tests renamed to `TestSysfs_<case>`.
- `internal/hw/intel_linux.go` — detail response with empty BDF no longer
  errors before the listing-BDF fallback; integrated GPUs keep
  `CapacityBytes` nil (borrowed system RAM was published as VRAM); generic
  `Intel(R) Graphics [0x…]` names yield to the PCI-table model.
- `internal/hw/intel.go` — Battlemage G21 gains `0xE215` (per
  intel/compute-runtime). The reviewer's claim that `0xE209` maps to
  "Arc B580" was NOT applied: sources conflict and the table's documented
  policy is unambiguous models only.
- `internal/hw/intel_linux_test.go` — `TestHardware_IntelXPUSMIAbsent` now
  pins `PATH` to an empty temp dir instead of assuming the host lacks
  xpu-smi; dead `xpusmiListing` const removed (staticcheck U1000).
- `internal/perf/monitor_unix.go` — removed the dead `readSysfs` stub
  (superseded by `trySysfs` in monitor_sysfs.go).

### Verification environment

No browser existed in the container; `pip install --break-system-packages
playwright` + `python3 -m playwright install chromium` + the needed apt
packages (`libglib2.0-0t64 libnss3 … libxkbcommon0 libasound2t64
fontconfig fonts-liberation` — skia FATAL-crashes without fontconfig)
gave a working headless Chromium. The selftest runs against a real server
(`go build -o build/llama-swap . && setsid nohup build/llama-swap …`) since
`/ui/...` module paths are absolute; `setsid` is required — plain `&`
background jobs get reaped when the tool shell command exits.

### Verification

```
__selftest.html (headless Chromium)   # 146/146 — +11: models panel ×7,
                                      # picker capability ×2, log concerns ×1,
                                      # stats split ×1
go test ./internal/perf/ ./internal/hw/ -count=1   # ok (3 new perf tests:
                                                   # dup-client VRAM, pdev-less
                                                   # via sysfs, multi-GPU skip)
make test-dev                         # all packages ok; staticcheck clean in
                                      # touched files (remaining U1000s are
                                      # pre-existing in d3dkmt/apple, untouched)
make gosec                            # 0 issues
aidc-scan                             # semgrep + gitleaks + gosec clean
go test -cover                        # perf 61.9%, hw 67.3%
```

### Notes

- The review comments should also be answered upstream: #1159's two P1s are
  real and fixed here; #1158's findings are fixed except the `0xE209`
  model-name claim (intentionally skipped, see above).
- The stats "active" set treats a model as active only if `/v1/models` or
  the SSE store knows it; if BOTH are unavailable the page falls back to the
  old single-table behaviour (everything active) rather than hiding rows.

---

## 2026-09-25 — Parts view: collapse/expand controls and pretty-printed tool payloads

### Goal

Operator feedback on the merged parts view:

1. Long contexts produce dozens of part blocks, all open — a scroll marathon.
   Add `Collapse all` / `Expand all` next to Copy.
2. Tool results arrive as one-line JSON blobs inside the boxes; render them
   pretty-printed.

### How

`internal/server/ui_dist/js/components/captureDialog.js`:

- `prettyIfJson(text)` (exported): when text parses as JSON it is re-rendered
  with 2-space indent; anything not JSON-shaped passes through untouched.
  Applied to `role:"tool"` message content, Responses-API
  `function_call_output.output`, and `tool_use` content-part inputs (the
  latter via the existing `prettyArgs`). Char/word/token counts are computed
  from the rendered text, so they track the pretty form.
- `requestPartsHTML(parts, {open})` — `open: false` renders every
  `<details>` block without the `open` attribute (default unchanged: open).
- Dialog state gains `partsOpen` (`undefined` = expanded default, reset per
  capture in `open()`); the request tab row shows `Collapse all` /
  `Expand all` buttons only while the Parts tab is active; clicking sets
  `partsOpen` and re-renders, so the choice survives the Copy button's
  "Copied!" re-render. Copy still copies the full text regardless of
  collapse state.

### Verification

```
__selftest.html (headless Chromium)   # 119/119 — 6 new tests:
                                      #   open option, prettyIfJson (JSON /
                                      #   non-JSON / empty / null), tool
                                      #   result pretty, plain-text result
                                      #   untouched, function_call_output
                                      #   pretty, tool_use input pretty
headless dialog drive                 # buttons render; 3/3 open → Collapse
                                      # all → 0 open → Expand all → 3 open;
                                      # tool result pre carries the indented
                                      # JSON; no page errors
```

---

## 2026-09-25 — UI ports: live chat stats (#1099), profile controls (#1170), Help topics (#1088), responsive chat (#1120)

### Live generation stats (#1099)

- `js/api/chat.js`: requests `stream_options.include_usage` (OpenAI) and
  llama.cpp's `timings_per_token`; `normalizeUsage` accepts OpenAI and
  Anthropic spellings incl. cached-token variants, `normalizeTimings` maps
  llama.cpp `prompt_n + cache_n` timings; all three stream parsers now emit
  `usage` on chunks. Sampling params `top_k` / `top_p` / `min_p` are plumbed
  into the request bodies (responses API: `top_p` only).
- `js/util/generationStats.js` (new, harness-tested): per-turn tracker with
  prompt/decode phase clocks, reasoning/answer chunk split, draft-token
  counts; chunk-based estimates are replaced by real usage when reported.
  `formatStatsLine` renders one readable line.
- `chatInterface.js` / `chatMessage.js`: live stats line under the streaming
  answer, frozen per-turn stats after completion; cancelled turns are marked
  "stopped".

### Profile mappings (#1170)

`modelsPanel.js` profile rows resolve their target against the model list:
live status dot (local only), link to the model detail page, Load/Unload
buttons reusing the panel's delegated handlers. Peer targets link without
controls; unresolved/disabled render as before.

### Help agent topics and controls (#1088)

`agent/docsSuggestions.js` (new): 37-question curated pool +
`pickSuggestions` (Fisher-Yates). The Help empty state offers 4 random topics
with a "New topics" refresh button and streamlined copy. Agent loop limit
8 → 16 iterations. Stale speculative-decoding KB article removed; docs search
description now cites "Docker health check" instead of draft models.

### Responsive chat (#1120)

Settings panel capped at `min(60vh, 26rem)` with internal scrolling, so a
large system prompt no longer stretches the page; system textarea gets a
bounded vertical resize; the three sampling params share a compact row;
mobile breakpoint tightens gutters and wraps the param row.

### Verification

```
go test -short -count=1 ./internal/server/ ./internal/docagent/  # ok
__selftest.html (headless Chromium)   # 135/135 across the batch
headless drives: combobox filter+select, agent-work counters/expansion,
fetch capture proving the request body carries stream_options,
timings_per_token, top_k/top_p/min_p; no page errors
```

### Notes

- `make eval-docs-agent` still needs a live model (see 2026-09-24 jq entry).
- The remaining upstream deltas are the tailcat stack (internal + #1091 UI)
  and the decision-skipped items (store split, kubeswap, release tooling,
  docker images).

---




## 2026-09-25 — UI ports: searchable model picker (#1153) and stable Work header (#1101)

### Model picker combobox (#1153)

`internal/server/ui_dist/js/components/modelSelector.js` rewritten from the
`<select>` dropdown into a search combobox: click or typing opens the list,
the query filters local models/aliases/peers in real time, ArrowUp/Down +
Enter + Escape navigate, outside pointerdown closes. Optional per-tab `match`
predicate floats models that fit the tab's needs to the top (marked ◆):
audio (audio input / transcriptions / speech), image (image output /
generation / image-to-image), speech, rerank. Model records in `api.js` now
carry `architecture` modalities for those checks. Pure helpers
`buildModelOptions` / `filterModelOptions` live in `util/modelUtils.js`.

### Stable Work header (#1101)

`internal/server/ui_dist/js/components/agentWork.js` now renders one
collapsible **Work** section per assistant response instead of a flat item
list. The collapsed header shows stable counters — reasoning characters ·
duration · tool-call count — with a spinner only while work runs; the label
never switches with the current item, so nothing flickers. Expansion state is
tracked across the frequent re-renders while streaming (click-driven, since
the `toggle` event fires after the default action and would restore stale
state).

### Verification

```
__selftest.html (headless Chromium)   # 135/135 — +3 picker option/filter tests
headless drive: combobox              # type "whi" filters to whisper; Enter
                                      # selects; input shows the selection
headless drive: agent work            # counters identical working vs done;
                                      # spinner toggles; expansion survives
                                      # re-renders; no page errors
```

---

## 2026-09-25 — Port upstream small-fix batch 2 (#1165, #1090, #1145, #1089)

### Goal

Final cheap wins from the upstream survey: cmdStop output logging, vllm
wrapper timeout cleanup, the comfyui endpoint rework + guide, and the Docs
Agent max_tokens raise. (Branch tip was first cleaned of a test README
commit by the operator.)

### What was picked

| Upstream commit | PR | Change |
|---|---|---|
| `e1526c8` | #1090 | vllm-wrapper: drop the custom `http.Transport`, use Go's default timeouts. Conflict resolved by removing the transport while keeping the fork's CORS comment on `ModifyResponse`. |
| `111d2d3` | #1165 | `cmdStop` stdout/stderr now go to the process logger; `WaitDelay` bounds the pipe copy so a backgrounded child cannot hang `Run()`; `ErrWaitDelay` is a warning. Conflict: kept the fork's `#nosec G204` line on `exec.Command`, added upstream's wiring. |
| `29d10df` | #1145 | ComfyUI handlers moved from `api.go` into `comfyui.go` (+282-line test suite); root-only start rule replaced by `comfyUIIgnorePaths` (static assets, `/ws`, `/api/jobs` — GET only, writes still start the model); 178-line KB guide; targeted swap-restriction patterns. `api.go` conflict resolved to upstream's deletion — its version strictly supersedes the fork's. |
| `8365956` | #1089 | Docs Agent max_tokens 4096 → 65536; hand-ported as a one-liner to `docsInterface.js` (upstream's Svelte/CLI half N/A). Long agent answers were being truncated at 4k. |

### Security-gate follow-ups

- gosec G710 fires on the moved `/comfyui/` redirect; suppressed at the exact
  line in `comfyui.go` (same false-positive verdict as before) and
  `docs/gosec-suppressions.md` updated: the site is now
  `internal/server/comfyui.go`, not `api.go`.

### Verification

```
go test -short -count=1 ./internal/... ./cmd/vllm-wrapper/  # all ok
make test-dev                                               # ok; same 4
                                                            # pre-existing staticcheck
make gosec                                                  # 0 issues
aidc-scan                                                   # semgrep/gitleaks clean
__selftest.html (headless Chromium)                         # 113/113
```

### Notes

- These commits are unsigned (container has no signing key); the operator
  re-signs the tip with the established
  `git rebase main --rebase-merges --exec 'git commit --amend --no-edit -S'`.
- With this batch, every small/medium upstream commit is ported. Remaining
  upstream deltas are the decision-gated ones: store interface split
  (`aecf92e`), kubeswap (`c5753ce`+), the tailcat stack, release tooling,
  docker images, and the agreed-last UI ports.

---

## 2026-09-24 — Port upstream jq-backed get_config for the Docs Agent (#1087)

### Goal

Fifth batch of the upstream survey: replace the Docs Agent's path-based
`get_config` with a jq query (upstream `a77f107`, updates upstream #1085) —
a large multi-model config no longer has to be paged through whole.

### How

- `internal/config/mcpprovider.go` (auto-merged): `get_config` evaluates a
  jq expression (gojq) against the running, credential-redacted config.
  Hardening, all carried over from upstream: 5s evaluation timeout, 200k
  value-node cap, 32 KB rendered-result cap, and a heap-growth guard
  (128 MiB, sampled every 10 ms) that can stop unbounded constructs like
  `[range(0; 5000000)]` — relevant because `/api/mcp` needs no credentials
  by default.
- `internal/server/apimcp.go` wiring + 300 lines of provider tests + a
  config eval-fixture helper landed with it.
- `evals/docs-agent/`: new jq cases (incl. holdout), fixture models, and an
  updated `run.sh`.
- `docs/kb/`: mcp-endpoint guide and README updated for the new tool.

### Adaptations for the fork

- Upstream's Svelte UI half of the commit (`ui/src/**` — Help page move,
  playground stores, suggestion lists) was dropped entirely: the fork's UI
  is hand-authored vanilla JS under `internal/server/ui_dist/`.
- The agent-facing prompt text was ported by hand instead: the fork keeps
  the Docs Agent system prompt in
  `internal/server/ui_dist/js/agent/docsAgentPrompt.js`, whose
  `config__get_config` bullet now documents the jq query form with the same
  examples upstream uses.
- `AGENTS.md` conflict resolved to the fork's version (upstream's change
  only renamed the Svelte page hosting the agent).
- `go.mod`: `github.com/itchyny/gojq v0.12.19` (+ `timefmt-go` indirect)
  added to the fork's dependency set; upstream's klauspost/compress bump
  not taken.

### Verification

```
go test -short -count=1 ./internal/...   # all ok, incl. new provider tests
make test-dev                            # ok; staticcheck: same 4 pre-existing
make gosec                               # 0 issues
__selftest.html (headless Chromium)      # 113/113; docsAgentPrompt.js imports clean
```

### Notes

- `make eval-docs-agent` (scoring the agent against a local model) could not
  run in this environment — it needs a llama-swap-served model. Run it once
  where a model is available to confirm the new cases pass.
- The UI-side Help page did not change: the fork's docsInterface.js already
  talks to `/api/mcp`, whose tool contract changed transparently.

---

## 2026-09-24 — Port upstream capcompat: automatic capability discovery (#1083/#1105)

### Goal

Fourth batch of the upstream survey: `internal/capcompat` (upstream `eeac3e6`,
the largest port at ~3.8k lines / 43 files) — automatic context and modality
discovery from upstream servers, cached across restarts.

### How it works (upstream design, adapted)

- On process `Ready`, the server probes the model's own proxy address
  (`capcompat.NewClient`) — never through the router, so TTL windows and
  concurrency slots are untouched — on its own goroutine.
- Adapters parse llama-server `/props` + `/v1/models`, vLLM `/v1/models`
  (incl. LoRA), and halogen `/health` + `/v1/models`.
- Results are stored via the store's new generic key/value cache
  (`cache` table) and survive model unload / proxy restart.
- `/v1/models`, the dashboard listing, and aliases resolve capabilities as
  `config.Merge(auto)`: configured values win field-by-field; a model with
  `capabilities.disableAuto: true` is never probed.
- A `ModelCapabilitiesChangedEvent` is emitted when a probe learns something
  new, so UI clients re-pull the listing.

### Adaptations for the fork

- Upstream's store is split (`internal/store` + `internal/store/sqlite`);
  the fork keeps its single-file store. The `CacheRepository` interface
  (`internal/store/cache.go`) landed as-is; the sqlite implementation was
  folded into `internal/store/store.go` as methods on `*Store`
  (`Cache()` returns the store itself), cache rows are pruned on start, and
  upstream's cache tests were moved into `package store`.
- Upstream's `00003_create_cache.sql` was renumbered to
  `00004_create_cache.sql` (the fork already has its own
  `00003_activity_src.sql` from the forwarded-headers port); the partial
  `internal/store/sqlite/` package was deleted.
- `ModelCapConfig` kept the fork's #915 fields (`max_output_tokens`,
  `reasoning`) and gained upstream's json tags, `disableAuto`, and `Merge`.
- `apigroup.go` keeps the fork's 10-value `renderCapabilities` signature but
  now renders the *resolved* capabilities.
- gosec G104 in `capcompat.go` (unhandled drain on the error path) fixed with
  `_, _ =` + comment.

### Verification

```
go test -short -count=1 ./internal/...   # all ok, incl. capcompat 517-line
                                         # test suite + store cache tests
make test-dev                            # ok; staticcheck: same 4 pre-existing
make gosec                               # 0 issues (after G104 fix)
aidc-scan                                # semgrep/gitleaks/gosec clean
__selftest.html (headless Chromium)      # 113/113, no page errors
```

### Notes

- `store.New` now runs `Cache().Prune(ctx)` at startup — in-memory stores
  start empty, file stores drop rows that expired while the process was down.
- The `cache` table is a general-purpose key/value API (callers own the key
  namespace); capcompat is its first user.
- Migration numbering: this fork's migrations diverge from upstream's
  (fork: `00003_activity_src`, `00004_create_cache`). Future ports touching
  migrations must renumber accordingly.

---

## 2026-09-24 — Port upstream global concurrency semaphore (#1110)

### Goal

Third batch of the upstream survey, per the agreed order (CORS → concurrency
semaphore → capcompat → jq config → kubeswap): `globalConcurrencyLimit`, a
top-level cap on concurrent inference requests across all models
(upstream `41ec321`, fixes upstream #1086).

### How

- `internal/server/concurrency.go` (added clean): token semaphore built on
  `golang.org/x/sync/semaphore`; `CreateConcurrencyLimitMiddleware(limit)`
  rejects with HTTP 429 (Retry-After honoured) once the limit is reached —
  requests are never queued.
- `internal/server/server.go`: the middleware joins `modelMWs` (top of the
  inference chain, right after auth) only when the limit is > 0, so a default
  config pays nothing.
- `internal/config`: `GlobalConcurrencyLimit int` field (fork's struct kept
  as-is otherwise), load-time validation `>= 0`, config test + schema +
  `docs/config.example.yaml` + capacity-and-queues guide landed from upstream
  automatically.

### Conflicts / adaptations

- `AGENTS.md`: upstream rewrote it for its own workflow — kept the fork's
  version in full.
- `go.mod`/`go.sum`: kept the fork's dependency set; promoted
  `golang.org/x/sync` to a direct dependency at upstream's `v0.22.0`
  (fork had v0.21.0 indirect) and ran `go mod tidy`. Upstream's x/sys bump
  was not taken.
- `internal/config/config.go`: fork's Config struct kept; only the new field
  added (upstream also regrouped fields and carries tailcat runtime state).
- `internal/docagent/golden_test.go`: expected config-example sections now
  include `globalConcurrencyLimit` alongside the fork's `security`/`pricing`.

### Verification

```
go test -short -count=1 ./internal/...   # all ok, incl.
                                         # TestServer_GlobalConcurrencyLimit
make test-dev                            # ok; staticcheck: same 4 pre-existing
make gosec                               # 0 issues
aidc-scan                                # gitleaks clean (tree committed)
```

### Notes

- The fork's `experimental-concurrency-refactor` branch predates this; the
  upstream semaphore is now the supported global cap. That branch should be
  reassessed (likely rebased or retired) rather than merged as-is.
- Interaction to know: the semaphore guards the inference chain only —
  /api, UI, health endpoints are not counted against the limit.

---

## 2026-09-24 — Port upstream CORS controls (#1133); browser self-test green

### Goal

Second batch of the upstream survey: the CORS hardening (biggest of the
"bigger features", done first per the agreed order) plus getting the
in-browser self-test runnable in this environment.

### Browser test setup

- Installed Playwright + Chromium (headless shell 153) in `/tmp/opencode/venv`
  with OS deps via `playwright install-deps`.
- Self-test served over HTTP (ES modules need a real origin):
  `ui_dist` symlinked as `/tmp/opencode/serve/ui`, `python3 -m http.server`.
- Result: **113/113 passed — all green**, no page errors. This is the first
  real-browser verification of the merged PR #25 (107 tests) plus this
  session's 6 M1/L2 tests.

### CORS port (upstream `769dbac`, + `6c36b88` follow-up)

Conflicts/adaptations (fork has no tailcat, no kubeswap, no global
concurrency limit yet, and keeps its own pricing block):

- `cmd/kubeswap/serve.go` hunk dropped (`git rm`) — kubeswap not ported yet.
- `cmd/vllm-wrapper/main.go`: kept the fork's custom transport, took
  upstream's updated comment (headers now stripped by llama-swap).
- `config-schema.json`: kept fork `pricing` + added upstream `security`.
- `docs/config.example.yaml`: added `security` example, dropped the tailcat
  example.
- `internal/config/config.go`: added `Security SecurityConfig`, dropped
  upstream's `tailcatEnabled` runtime state.
- `internal/docagent/golden_test.go`: expected-sections list gained
  `security` only (not `tailcat`/`globalConcurrencyLimit`).
- `internal/server/auth.go`: old hardcoded permissive `CreateCORSMiddleware`
  and its sanitize helpers deleted — replaced by new `cors.go` (added clean).
- `internal/server/server_test.go`: ported upstream's
  `newTestServerWithConfig` helper (adapted to the fork's `store.New`),
  dropped the obsolete `TestServer_CORSPreflight`.
- `6c36b88` is an ancestor of `769dbac` upstream; its auth.go fix is already
  superseded by `cors.go`, but its `api.go`/`api_test.go` hunks still matter:
  the `/api/tags` Origin echo was removed (redundant in permissive mode and a
  bypass of `allowedOrigins` in restrictive mode), with the actual-response
  regression test added.

### Security-gate cleanup (`aidc-scan --all`)

Pre-existing findings surfaced by the first full-repo scan, fixed:

- `internal/server/captures_test.go`: `math/rand` → inline deterministic
  xorshift64 (keeps reproducibility, drops the flagged import).
- `docker/build-container.sh`: quoted `cd`, loop-based ARCH check (SC2199/
  SC2076/SC2145), `local`/assign separation (SC2155).
- `scripts/uninstall.sh`: quoted `command -v` instead of unquoted `which`.

### Verification

```
go test -short -count=1 ./internal/...   # all ok
make test-dev                            # ok; staticcheck: same 5 pre-existing
                                         # findings (internal/perf, server.go,
                                         # swaputil) — untouched by this session
make gosec                               # 0 issues
aidc-scan --all                          # all scanners clean
__selftest.html (headless Chromium)      # 113/113, no page errors
```

### Notes

- staticcheck's 5 pre-existing findings remain open and predate this session
  (`d3dkmt_types.go` unused fields, `monitor_unix.go` `readSysfs`,
  `server.go:283` TrimPrefix, `swaputil/http.go` unused assignment) — flagged
  for a separate decision, since the perf code is Windows/sysfs-specific.
- Upstream also strips CORS headers in the peer proxy and kubeswap; the peer
  hunk landed as part of `769dbac` (staged file `internal/router/peer.go`).

---

## 2026-09-24 — Upstream ports: forwarded headers, totals-after-prune, TTL, zstd, tabbyAPI

### Goal

Pull five small, high-value upstream fixes into the fork (all Go-side, no UI
impact), per the 2026-09-24 upstream survey (fork main was 37 commits behind
`mostlygeek/llama-swap`).

### What was picked

| Upstream commit | PR | Change |
|---|---|---|
| `8fa8589` | #1104 | tabbyAPI usage extraction (`prompt_tokens_per_sec`, `completion_tokens_per_sec`, `total_time`) |
| `0e1f797` | #1123 | single bounded shared zstd encoder replaces per-core sync.Pool |
| `21bc145` | #1095 | TTL idle window starts when the model is ready, with regression test |
| `2edad4a` | #1130 | `X-Forwarded-For`/`X-Real-IP` support; activity `src` source attribution |
| `96e6f94` | #1136 | stats `TotalRequests` = `MAX(id)` so totals survive pruning |

### Adaptations (upstream base differed)

- `2edad4a` assumed upstream's tailcat and store-split (`internal/store/sqlite/
  activity.go`) work, which the fork has not picked. Adaptations:
  - `activitySource()` in `internal/server/metrics.go` was added **without**
    the `tailcat.SourceFromContext` preference (fork has no tailcat); the
    forwarded-header fallback and `ip:` fallback are verbatim upstream.
  - `forwardedIP()` + `clientIP()` refactor landed cleanly in
    `internal/server/log.go` from the same commit.
  - Persistence was added for the fork's single-file store: `ActivityLogEntry.Src`
    (`json:"src"`), `src` in the activity INSERT/SELECT and sort whitelist
    (`internal/store/store.go`), plus new goose migration
    `00003_activity_src.sql` (`ALTER TABLE activity ADD COLUMN src TEXT NOT
    NULL DEFAULT ''`). Upstream's optional `idx_activity_src_created_id`
    index was skipped — the fork has no src-filtered queries yet.
- `96e6f94` only existed as a diff against upstream's split store; the
  one-line change (`COUNT(*)` → `COALESCE(MAX(id), 0)`) and its regression
  assertions were applied by hand to `ActivityStats` and
  `TestStore_PruneActivity` in the fork's layout, with a comment explaining
  the MAX(id) rationale.

### Verification

```
go test -short -count=1 ./internal/...   # all packages ok
make test-dev                            # go test + staticcheck
make gosec                               # 0 issues (GOOS linux/darwin/windows)
aidc-scan                                # gitleaks clean; semgrep clean on the UI half earlier
```

- staticcheck reports 5 findings, all verified pre-existing on `main`
  (`internal/perf`, `internal/server/server.go:283`, `internal/swaputil`):
  none are in files touched by this session.
- `2edad4a`'s `activitySource`/forwarded-header tests pass unmodified against
  the no-tailcat adaptation.
- The fork's `src` persistence is covered by existing store round-trip tests
  via `InsertActivity`/`ListActivity` and by `TestStore_PruneActivity` for the
  totals change.

### Notes

- `src` values are not yet displayed in the Activity UI; the column is in the
  API payload (`src` JSON key) and sortable. UI display can ride along with
  the upcoming UI-porting round.
- `aidc-scan` scoped run found nothing after commits; it scopes to a dirty
  tree, so the Go half was verified by `make gosec` + gitleaks instead.

---

## 2026-09-24 — Parts view: Responses-API function items and CJK-aware token estimates

### Goal

Follow-ups from the code review of PR #25 (parts view):

- **M1** — Responses-API `input[]` items of type `function_call` and
  `function_call_output` carry neither `role` nor `content`, so
  `splitRequestParts()` silently dropped them, despite responses-API support
  being a headline claim.
- **L2** — the token estimate charged every character at chars ÷ 4, which
  under-counts CJK text roughly 4x (CJK tokenizes at close to one token per
  character).

### How

`internal/server/ui_dist/js/components/captureDialog.js`:

- The message loop gained two early-return branches before the role-based
  handling: `msg.type === "function_call"` pushes a `tool_call` part with the
  decoded arguments (`prettyArgs(msg.arguments)`, label carrying the call
  name); `msg.type === "function_call_output"` pushes a `tool`-role message
  part from `contentText(msg.output)` with the `call_id` in the label. Content
  arrays (`[{type:"output_text",...}]`) flatten via the existing `contentText`.
- `estimateTokens()` now counts CJK characters (Han, Hiragana, Katakana,
  Hangul via a `\p{Script=...}` regex) at one token each and applies chars ÷ 4
  to the remainder; empty text stays 0 and any non-empty text stays ≥ 1. The
  totals note now reads "≈1 per CJK char, other chars ÷ 4".

### Verification

- No Node/Chromium available in this environment, so the changed algorithms
  were verified via a faithful Python transliteration of `estimateTokens` /
  `splitRequestParts` run against the new self-test assertions — all passed
  (CJK rates, mixed CJK/latin, both function-item branches, content-array
  output, request-order preservation, plus regressions for the pre-existing
  request shapes and `null` returns).
- `internal/server/ui_dist/__selftest.html` gained 6 tests (2 CJK estimate,
  4 function-item) — to be exercised by the next headless browser run of the
  self-test harness.
- `make test` passes (UI assets embedded and served unchanged; no Go code
  changed).

### Notes

- `estimateTokens` iterates by code point, so astral-plane characters count as
  one CJK/non-CJK unit while `s.length` counts UTF-16 units — the estimate
  slightly over-counts emoji-heavy text, which is acceptable for a labelled
  approximation.

---

## 2026-09-21 — Activity capture dialog: request-body parts view

### Goal

Issue #24 ("Activity View enhacement"): when a request contains multiple parts,
show them separately — system prompt, user prompt, tool calls — with a word
count and, if possible, a token count for each.

### Why

The capture dialog rendered the request body as pretty-printed JSON only, so a
multi-turn tool-using request had to be read as one blob: the system prompt, the
individual messages, tool calls and the tool schemas were all mixed together and
there was no sense of how the prompt budget was spent across them.

### How

`internal/server/ui_dist/js/components/captureDialog.js` — the UI is hand-authored
ES modules with no build step, so the served files are edited directly:

- `countWords(text)` / `estimateTokens(text)` — words split on whitespace runs;
  tokens are `max(1, chars ÷ 4)`. There is no tokenizer in the tree (the proxy
  only forwards `/v1/messages/count_tokens` upstream), so the estimate is
  labelled as such everywhere it is displayed.
- `contentText(content)` flattens a `content` value — plain string, array of
  typed parts (`text`/`input_text`, `image_url`, `input_audio`, `tool_use`,
  `tool_result`) or arbitrary object — into display text.
- `splitRequestParts(body)` returns `{parts, totals}` with one entry per
  readable piece: top-level `system` and `instructions`, one part per
  `messages[]` item keyed by role, one part per `tool_calls` / legacy
  `function_call` (arguments JSON-decoded and re-indented), one part per tool
  result (label carries the `tool_call_id`), a `tools`/`functions` part for the
  schemas, and the bare `prompt`/`input` of the completions and responses APIs.
  Returns `null` when the body carries none of these (audio, images,
  embeddings, rerank), so the parts tab simply does not appear.
- `requestPartsHTML(parts)` / `requestPartsText(parts)` render the view and the
  plain-text form used by the dialog's Copy button; all model-supplied text goes
  through `escapeHtml`.
- `requestPartsFor(rawBody)` memoizes the parse of the last body so tab switches
  do not re-parse multi-megabyte prompts.
- The Request Body tab row becomes `Parts | Pretty | Raw` for such bodies, and
  `defaultReqTab()` lands multi-part requests on `Parts` (single-part bodies and
  non-JSON bodies keep the previous pretty/raw behaviour). A stale `parts`
  selection falls back to `pretty` if the body has no parts.

`internal/server/ui_dist/css/app.css` styles the parts blocks
(`.capture-parts`, `.capture-part`, role-coloured `.capture-part-role--*`,
monospaced stats line).

### Commands

```
make test                                  # go test -short -count=1 ./internal/...
gofmt -l .                                 # clean
go vet ./internal/server/                  # clean
python3 ../verify24_parts_view.py          # headless Chromium checks
```

### Verification

- `internal/server/ui_dist/__selftest.html` (the repo's in-browser test harness)
  gained 20 tests over `countWords`/`estimateTokens`/`splitRequestParts`/
  `requestPartsHTML`/`requestPartsText`, covering every request shape, the
  tool-call/tool-result labelling, content-array flattening, totals, the
  no-parts `null` return and HTML escaping. Headless Chromium run:
  **107/107 passed — all green**.
- The dialog itself was driven in the same browser session with a synthetic
  capture (system prompt + user + tool_call + tool result + assistant + tool
  schema): tabs render `Parts | Pretty | Raw`, the request lands on `Parts`, the
  six parts carry the expected labels and counts (`6 parts · 189 chars · 30
  words · ≈49 tokens`), switching to Raw and back preserves the parts, and a
  single-message body still opens on `Pretty`. No page errors.
- `make test` (go test -short ./internal/...) passes: the UI is embedded and
  served unchanged (`TestServer_EmbeddedUIAssets`, `TestServer_ServeUI_*`).
- No Go code changed, so `make gosec` is unaffected.

### Notes

- Token counts are an approximation by design. Exact per-part counts would need
  a tokenizer: either a llama.cpp `/tokenize` round-trip per part through a new
  server-side breakdown endpoint, or a bundled tokenizer in the UI. The estimate
  is labelled `≈` and the totals line states the formula, so nobody mistakes it
  for a server-reported number.
- Empty parts are skipped — an assistant turn that only carries tool calls
  contributes its tool-call part, not an empty message part — and a body with no
  recognizable prompt keys returns `null`, so the parts tab stays hidden.
- Follow-up ideas (not implemented): show the server-reported prompt token count
  from the activity row next to the estimate, and offer the same breakdown for
  the response body.

---

## 2026-09-10 — config: fix TestConfig_LoadWindows after pricing defaults

### Symptom

GitHub Actions Windows runner failed `make test-all` with
`TestConfig_LoadWindows` (internal/config/config_windows_test.go:293):
the loaded `Config` had `Pricing{Currency:"USD", USDToINR:95}` while the
test expected the zero value `{Currency:"", USDToINR:0}`.

### Diagnosis

The pricing feature (Stats-page cost estimates) added normalization in
`PricingConfig.Validate()` (internal/config/pricing.go): an unset
`currency` becomes `USD` and a zero `usdToINR` becomes
`DefaultUSDToINR` (95). `TestConfig_LoadPosix` — the `!windows` twin —
was updated with the normalized `Pricing` block in its expected
`Config`, but the `//go:build windows` copy was not. The file only
compiles on Windows, so Linux dev/CI never caught the staleness; only
the Windows leg of the GitHub Actions matrix did.

### Change

- `internal/config/config_windows_test.go`: added the same expected
  `Pricing: PricingConfig{Currency: "USD", USDToINR: DefaultUSDToINR}`
  to `TestConfig_LoadWindows`'s expected struct, in the same position
  as the posix test (between `Upstream` and `Routing`).

Test-only change; no production code touched.

### Commands

- `GOOS=windows go test -c -o /dev/null ./internal/config` — compiles
  (the test cannot execute on Linux; compilation is the available check)
- `go test -race -count=1 ./internal/config/` — ok
- `gofmt -l internal/config/` — clean
- `make test-all` — ok (full race suite)
- `make gosec` / `aidc-scan` — see session log

### Verification

Windows CI is the only place the test runs; the compile check plus the
byte-identical expected block to the passing posix twin (which asserts
the same normalization path through `Load`) give confidence the Windows
run is green again.

### Notes

Follow-up to the pricing commit ("stats shananigans", 79ac1a0). The
other Windows-only test files (internal/hw/hardware_windows_test.go,
internal/perf/d3dkmt_windows_test.go, internal/perf/pdh_windows_test.go)
do not compare `Config` structs and are unaffected.


### Symptom

After deploying the xpu-smi probe to dumbo, the Hardware page showed the
Arc Pro B70 with `31.9 GiB (Dedicated)` but **Architecture: Not detected**
and **Power Limit: Not detected** — both had worked before the change.

### Diagnosis

Two independent defects:

1. **Regression (the important one):** the xpu-smi refactor introduced
   `detectDRMSysfsFrom(sysRoot)` and rewired the render-node check to
   `filepath.Join(sysRoot, "dev", "dri")` → `/sys/dev/dri`, which does not
   exist — render nodes live at `/dev/dri`, a different hierarchy from
   sysfs. `hasAccessibleRenderNode` therefore failed for every card on a
   real host and `detectDRMSysfs` returned nothing, losing the sysfs
   record that supplied architecture (PCI-ID table), power limit, and
   driver-module name. The unit test missed it because its fixture
   created `renderD128` under the temp sysfs root's own `dev/dri`,
   mirroring the wrong path.
2. **Classification gaps (pre-existing):** `intelModelByID` had B50/B60
   swapped (`0xE211` is B60, `0xE212` is B50 per pci.ids) and no entries
   for the Battlemage G31 dies (`0xE222` Arc Pro B65, `0xE223` Arc Pro
   B70) — although both G31 IDs were already in the architecture table,
   so sysfs-side architecture for the B70 worked before the regression.

### Change

- `internal/hw/detect_linux.go`: `detectDRMSysfsFrom(sysfsRoot, driRoot)`
  takes **two** roots; production wiring passes `/sys` and `/dev/dri`.
  A comment records that the hierarchies are distinct.
- `internal/hw/intel_linux_test.go`: the sysfs fixture uses disjoint temp
  directories for the sysfs tree and the DRI tree, so joining them under
  one root fails the test (this is the guard that was missing).
- `internal/hw/intel_linux.go`: the xpu-smi record now maps
  `pci_device_id` through `intelGPU()` to fill Architecture (and a model
  fallback), so it is populated even where sysfs is unavailable; the
  driver name is inferred from the branded version prefix (`I915_` →
  i915, `XE_` → xe) instead of being hardcoded `xe` (wrong for i915
  Flex cards) — bare versions like dumbo's `17012946` leave the name for
  sysfs to fill.
- `internal/hw/intel.go`: Battlemage comment split G21/G31; model table
  fixed — `0xE211` Arc Pro B60, `0xE212` Arc Pro B50, `0xE222` Arc Pro
  B65, `0xE223` Arc Pro B70 (verified against the pci.ids database and
  torvalds/linux `include/drm/intel/pciids.h`).

### Tests

- Fixture test now proves a card is detected with render nodes in a root
  disjoint from sysfs (fails under the `/sys/dev/dri` bug).
- `TestHardware_IntelXPUSMIB70`: dumbo's exact record — Battlemage from
  `0xE223`, nil driver name for a bare numeric version, 32 GiB dedicated.
- `TestHardware_IntelXPUSMII915DriverName`: I915_ prefix infers i915.
- `TestIntelGPU_DiscreteWithModel` / `BattlemageArchOnly` updated for the
  corrected B50/B60 and new B65/B70 entries.
- Merge test rebuilt to use a no-`pci_device_id` fixture so it still
  proves the sysfs record contributes architecture and driver name.

### Commands

- `go test -run "TestHardware_Intel|TestIntelGPU" ./internal/hw/` — 14 passed.
- `make test-dev` — all packages ok (go test + staticcheck).
- `make gosec` — 0 issues (linux, darwin, windows).
- `aidc-scan` — clean.

### Notes

Lesson recorded: a fixture that mirrors the code's (wrong) path
convention instead of the real filesystem layout passes while production
breaks — fixture layouts for path-based code should be modeled on the
real host hierarchy, and refactors that parameterize hardcoded paths
need extra suspicion when the paths span different filesystem roots.

---

## 2026-09-09 — hw: Intel dGPU VRAM via xpu-smi (was "Shared System")

### Symptom

On the dumbo server (Intel graphics), the Hardware page showed the GPU's
memory as `Shared System` with no capacity, while `xpu-smi` on that host
correctly reports 32 GB of VRAM.

### Diagnosis

`internal/hw/detect_linux.go` `detectDRMSysfs` classifies every DRM device
without a readable `mem_info_vram_total` sysfs file as `shared_system`. On
this host the Intel driver stack does not expose that file for the card, so
the discrete GPU fell into the integrated-GPU bucket. NVIDIA and AMD each
have a CLI probe (`nvidia-smi`, `rocm-smi`) that merges over the sysfs
record by PCI identity — Intel had none; only the PCI-ID architecture/model
table in `intel.go`.

### Change

- `internal/hw/intel_linux.go` (new): `detectIntel` probe using
  `xpu-smi discovery -j` to list devices, then `xpu-smi discovery -d <id> -j`
  per device for full detail (the bare listing omits memory). Maps
  `memory_physical_size_byte` to `dedicated` capacity; a `device_type`
  containing "integrated" keeps `shared_system`. Merges with the sysfs
  record via normalized PCI BDF (`normalizePCIIdentity`), so sysfs still
  contributes architecture (e.g. Alchemist/Battlemage from the PCI-ID
  table) and power limits where xpu-smi's record is thinner.
- `internal/hw/detect_linux.go`: `detectPlatform` runs `detectIntel` after
  AMD and before sysfs (merge order: existing non-null value wins, so the
  authoritative CLI probe must come first — same pattern as NVIDIA/AMD).
  `detectDRMSysfs` refactored to `detectDRMSysfsFrom(sysRoot)` and
  `hasAccessibleRenderNode(devicePath, deviceRoot)` now takes roots, making
  the sysfs path testable off the live `/sys`.
- Driver name in the xpu-smi record is `xe` with xpu-smi's
  `driver_version` string (that string is driver-branded, e.g.
  `XE_1.0.4_...` / `I915_...`).

gosec G204 on the `xpu-smi` invocation is suppressed inline (fixed binary +
integer device id, same pattern as `nvidia-smi`/`rocm-smi` calls); ledger
`docs/gosec-suppressions.md` updated (G204 ×8, total 92).

### Tests

`internal/hw/intel_linux_test.go` (new, captured-JSON parser tests, no
local hardware needed):

- Flex 170 detail JSON → dedicated + 14942253056 bytes + driver version.
- `device_type: "Integrated GPU"` stays `shared_system`.
- Missing memory fields → dedicated without invented capacity.
- BDF normalization of xpu-smi's domain-qualified form.
- `detectIntel` returns nil without xpu-smi on PATH.
- Merge test: xpu-smi `dedicated`+capacity wins over a sysfs
  `shared_system` record for the same PCI address, sysfs architecture
  preserved.
- Sysfs fixture test (`detectDRMSysfsFrom`): `mem_info_vram_total`
  present → dedicated (regression guard for the pure-sysfs path), ATS-M
  device ID resolves to Alchemist.

### Commands

- `go test -v -run "TestHardware_Intel" ./internal/hw/` — 7 passed.
- `make test-dev` — ok (go test + staticcheck).
- `make gosec` — 0 issues (linux, darwin, windows).
- `go test -cover ./...` — 1501 passed in 31 packages.
- `aidc-scan` — clean.

### Verification notes

- Live verification on dumbo requires the rebuilt binary on that host;
  expected result: Flex/Arc card shows `Dedicated` with ~32 GB (xpu-smi's
  `memory_physical_size_byte`).
- xpu-smi JSON field names verified against intel/xpumanager source
  (`ial/cmn/cmd_discovery.cpp`): listing uses `device_list[].device_id` /
  `pci_bdf_address`; per-device detail uses `device_name`, `device_type`
  ("Discrete GPU" / "Integrated GPU"), `driver_version`, and
  `memory_physical_size_byte` (bytes, promoted to a JSON number).

---

## 2026-09-09 — UI: populate Build Information (was always "unknown")

### Symptom

The Settings page's "Build Information" card (and the header connection
tooltip) showed `unknown` for Version, Commit Hash, and Build Date, even
though `GET /api/version` returns correct values and the binary is built
with `-ldflags -X main.version/main.commit/main.date` (Makefile).

### Diagnosis

The UI's `versionInfo` store (`ui_dist/js/api.js`) was initialized to
`"unknown"` placeholders and never updated: no code fetched `/api/version`,
and the SSE event stream (`handleAPIEventMessage`) has no version event.
The Settings page and header subscribe to the store, so they rendered the
initial placeholders forever. The store was ported from the old Svelte UI
(`stores/api.ts`) but the code that populated it was lost in the port.

### Change

- `internal/server/ui_dist/js/api.js`: new `fetchVersionInfo()` — fetches
  `GET /api/version` once and populates `versionInfo`, keeping "unknown"
  defaults on HTTP error or network failure (non-fatal).
- `internal/server/ui_dist/js/main.js`: calls `fetchVersionInfo()` at boot,
  right after `enableAPIEvents(true)`.

Also removed `max-width: 34rem` from `.page-settings`
(`ui_dist/css/newpages.css`) so the Settings page uses the full content
width (per user request in the same session).

### Commands

- `go test -short ./internal/server/` — 365 passed (covers UI
  serving/embedding via `internal/server/ui_test.go`).
- `aidc-scan` — clean.

### Verification

Rebuilding and loading the UI now fills the Build Information card from
`/api/version`; on a server built with plain `go build` (no ldflags) it
will show the compile-time defaults (`0` / `abcd1234` / `unknown`) rather
than a fetch failure.

### Notes

- `node` is not available in this container, so the modified ES modules
  were syntax-checked by review only; browser loading is exercised by the
  existing UI serving tests only at the HTTP layer.

---

## 2026-09-09 — Port upstream #1075: set-if-undefined params via `?` key suffix

### What / goal

Surveyed the 12 upstream commits since this fork's baseline (`7a14664`) and
the user picked the port of upstream PR #1075 (fixes upstream issue #1052):
a `setParams`/`setParamsByID` key ending in `?` (e.g. `max_tokens?: 4096`)
is **set-if-undefined** — applied only when the request does not already
carry that parameter. Plain keys keep forcing their values; a config that
never uses the suffix behaves exactly as before.

### Porting notes (why not a cherry-pick)

Upstream's `filters.go` lacks this fork's `SetParamsByMatch` (upstream PR
#934 was never merged upstream; the fork carries its own implementation), so
the patch was merged by hand:

- `internal/config/filters.go` — refactored `SanitizedSetParams` /
  `SanitizedSetParamsByID` to delegate to a shared `sanitizeParams()`
  (upstream's refactor, which also de-duplicates the fork's copies) returning
  `(params, keys, soft)` where `soft` marks `?`-spelled keys (suffix
  stripped). Hard spelling wins when both `key` and `key?` exist; `model?`
  stays protected; a bare `?` key is ignored; `soft` is nil when empty.
- `internal/server/filters.go` — `applyFilters` skips a soft key when
  `gjson.GetBytes(body, key).Exists()` at its pipeline stage. The fork's
  pipeline is `stripParams | setParamsByMatch | setParams | setParamsByID`
  (upstream has no byMatch stage), so a stripped key counts as undefined and
  a key set by an earlier stage (byMatch rule or setParams) counts as
  defined.
- `MatchRule.SanitizedSet()` (fork-only feature) intentionally unchanged —
  upstream scope covers `setParams`/`setParamsByID` only.

### Docs

- `config-schema.json`: `?` suffix documented in model `setParams`,
  `setParamsByID`, and peer `setParams` descriptions.
- `docs/config.example.yaml`: model + peer `setParams` comments and a
  `max_tokens?: 4096` example (feeds the MCP doc agent automatically).
- `docs/kb/guides/api-integration/set-if-undefined.md` (new, adapted to name
  the fork's byMatch stage in the pipe order).
- `docs/kb/guides/api-integration/filters-and-request-rewriting.md`:
  set-if-undefined paragraph, pipe-order note, and the Order of operations
  list gained the previously missing `setParamsByMatch` step.

### Tests

- `internal/config/filters_test.go`: soft-suffix stripped/reported,
  hard-wins-over-soft, protected param cannot be soft, bare `?` ignored, and
  per-alias `?` cases for both sanitize functions (ported from upstream's
  table additions).
- `internal/server/filters_test.go`: seven new `applyFilters` subtests
  covering applied-when-missing, request-value-wins, `0`/`false`/`null`
  counting as sent, stripped-then-refilled, dotted path keys, byID no-op
  after setParams, and the issue #1052 pipeline example.

### Commands

- `go test ./internal/config/ ./internal/server/ -run "Filters|Filter"` → ok
- `go test ./internal/config/ ./internal/server/ ./internal/docagent/` → ok
- `make test-dev` → all packages ok; `make gosec` → 0 issues
- E2E: ran the binary with `setParams: {temperature: 0.7, max_tokens?: 4096}`
  against the fake responder — a request carrying `max_tokens: 100` kept 100;
  one without gained `max_tokens: 4096`; both got `temperature: 0.7`.

### Verification notes

First `aidc-scan` run after the port flagged 2 gitleaks findings — both the
literal placeholder `nodekey:0123456789abcdef…` from tailcat documentation in
git history (one commit is this fork's since-removed tailcat experiment, one
is upstream's tailcat commit on the fetched `upstream` ref). None exist in
the working tree; `trufflehog filesystem` reports zero secrets. Fingerprints
registered in `.gitleaksignore` following its documented convention, and
`aidc-scan` is clean again.

---

## 2026-09-09 — Stats page: approximate token costs + compact number display

### What / goal

Two Stats-page (`/ui/#/stats`) requests:

1. An "approximate cost of tokens" column alongside the existing totals.
2. Optionally compress large counts to M/B/T suffixes, controlled by a
   setting.

Design brainstormed with the user. Decisions:

- Pricing source: a real `pricing:` config block (validated by the Go config
  loader), **plus** per-browser overrides in the UI Settings page. Models
  without their own pricing fall back to defaults; the cost display can be
  turned off in Settings.
- Currency: USD default, INR alternate, with an INR-per-USD ratio
  configurable both in config (top-level `pricing.usdToINR`, default 95) and
  in the UI.
- Cost formula: cached tokens are a *subset* of prompt tokens in llama.cpp,
  so they are deducted from billable input:
  `(input − cached)×input_rate + cached×cached_rate + output×output_rate`,
  all divided by 1M (rates are $/1M tokens). When a model has no `cached`
  rate, cached tokens bill at the input rate (the OpenAI-style default).
- Cost display: adaptive precision (`~$12.34` ≥ $0.01, four decimals down to
  $0.0001, `<0.0001` below that, `—` for zero/unconfigured).
- Compact numbers scope: Stats page only.

### Change — backend

- `internal/config/pricing.go` (new): `PricingRates` (`input`, `output`,
  optional `cached`, all USD per 1M tokens, `>= 0` validation) and
  `PricingConfig` (top-level `pricing:` section: `currency` USD|INR,
  `usdToINR` default `DefaultUSDToINR = 95`, `defaults PricingRates`).
  `Validate()` normalizes (empty currency → USD, zero ratio → 95).
- `internal/config/model_config.go`: `ModelConfig.Pricing *PricingRates`
  (`yaml:"pricing"`); pointer so "not set" (inherit defaults) is distinct.
- `internal/config/load.go`: validates top-level pricing and every model's
  pricing during load (errors name the model, e.g. `model m1 pricing.output`).
- `internal/server/apipricing.go` (new): `APIPricing` snapshot
  (`currency`, `usd_to_inr`, `defaults`, `models: {modelId: rates}` — only
  models with a pricing block listed) served at `GET /api/metrics/pricing`
  and embedded in the `/api/metrics/stats` response as a `pricing` key (the
  handler now encodes `struct { store.ActivityStats; Pricing APIPricing }`,
  so the existing JSON shape is unchanged apart from the new key). Normalizes
  blank currency/zero ratio so consumers never see a degenerate snapshot.
  No locking needed: `s.cfg` is immutable per Server instance (hot reload
  creates a new Server).
- `internal/config/config-schema.json`: shared `pricingRates` definition,
  root `pricing` property, model-level `pricing` property.
- `docs/config.example.yaml`: documents the top-level `pricing:` section and
  a per-model example (the MCP doc agent indexes this file, so its golden
  section list in `internal/docagent/golden_test.go` gained `pricing`).

### Change — frontend (vanilla ES modules, no build step)

- `js/util/format.js`: `formatCompactNumber()` (3 significant digits with
  M/B/T suffixes from 1e6 up; full locale format below) and `formatMoney()`
  (adaptive precision, `~` prefix, `—` for zero/missing).
- `js/util/pricing.js` (new): `resolveRates()` (model config block is
  authoritative; otherwise UI default rates per field, falling through to
  server defaults), `estimateCostUSD()` (cached-deducted formula),
  `toDisplayCurrency()`/`currencySymbol()`/`formatCost()`.
- `js/preferences.js` (new): `persistent()` stores —
  `stats-compactNumbers` (off), `stats-showCost` (on), `stats-currency`
  ("" = follow server), `stats-inrPerUsd` (0 = follow server),
  `stats-defaultRates` (null fields = follow server).
- `js/pages/stats.js`: sortable `Est. Cost` column (cost header/cells appear
  only when `showCost` is on; `renderHeader()` adds/removes the `th`, the
  colspan tracks 9/10), "Est. Cost" summary tile (sum of per-model costs),
  compact formatting with exact-value `title` tooltips on the four count
  columns, and live re-render on preference changes (subscriptions cleaned
  up in `destroy()`).
- `js/pages/settings.js`: new "Stats page" card — compact-numbers toggle,
  show-cost toggle, currency segmented control (Auto/USD/INR; the INR-rate
  input is disabled only for USD since Auto may resolve to INR), INR-per-USD
  input, and per-field default-rate inputs whose placeholders show the
  server's configured defaults (fetched from `/api/metrics/pricing`).
- `css/newpages.css`: `.settings-number-input`, `.settings-rates-row`,
  `.settings-rates-field`.

### Commands

- `go test ./internal/config/ -run TestConfig_Pricing` → ok
- `go test ./internal/server/ -run "TestServer_APIMetricsPricing|TestServer_APIMetricsStats"` → ok
- `bun build --no-bundle` on every touched JS module → parses/resolves
- `bun /tmp/opencode/pricing-selftest.js` → formatter/cost unit checks ALL PASS
- `make test-dev` → all packages ok (staticcheck binary absent in env)
- `make gosec` → 0 issues across linux/darwin/windows
- `aidc-scan` → semgrep + gitleaks + gosec clean
- End-to-end: built the binary, ran it with a priced config
  (`/tmp/opencode/e2e-config.yaml`), sent one chat completion, confirmed
  `/api/metrics/pricing`, `/api/metrics/stats` (now including `pricing`), and
  the served UI modules (`/ui/js/...` → 200).

### Verification

Backend unit tests cover defaults, valid/invalid YAML (bad currency,
negative ratio/rates), API snapshot shape, stats-embedding, and the
unconfigured fallback. The JS pricing selftest exercises rate precedence
(model config > UI defaults > server defaults), the cached-deduction math
(600k×2.5 + 400k×1.25 + 500k×10 = $7.00/1M), INR conversion (~₹665.00), and
compact/money formatting edge cases. `make test-dev`, `make gosec`, and
`aidc-scan` all clean.

### Notes

- Caught in review: `renderHeader()` initially queried `[data-cost-th]`
  which was never set — the cost column would have been appended on every
  re-render. Fixed to query `th[data-sort="cost"]`.
- Caught by the selftest: an earlier `resolveRates()` let a model's omitted
  `cached` inherit the *server default* cached rate; per the documented
  semantics a model pricing block is authoritative (omitted cached bills at
  the model's input rate), so the fallback chain only applies to models
  without a pricing block.
- JSON cannot distinguish "model pricing omitted `cached`" from
  "`cached: null`" (Go `*float64(nil)` marshals to `null`), which is exactly
  the same meaning here — convenient, not a limitation.
- Pre-existing dead `loading` flag in `stats.js` removed while touching the
  file.

---

## 2026-09-09 — Fix Activity page failing to render rows (`pinningId` scope)

### What / symptom

The `#/activity` table stopped populating after the pin-button change
(2026-09-06): no request rows rendered and captures could not be viewed.
Console showed, once per refresh:

```
activityTable.js:447 Failed to refresh activity: ReferenceError: pinningId is not defined
    at cellHtml (activityTable.js:118:20)
    at renderBody (activityTable.js:329:29)
    at refresh (activityTable.js:443:7)
```

### Why

`8b143d3` added the capture pin/unpin buttons and made `cellHtml` read
`const busy = pinningId === m.id;` when rendering the Capture column.
`cellHtml` is a module-scope helper; `pinningId` is a local of the
`ActivityTable()` closure (used by the click handler), so every row with
`has_capture || pinned` threw a `ReferenceError` mid-`renderBody`. The throw
was swallowed by `refresh()`'s `catch` (logged as "Failed to refresh
activity"), leaving `rows` assigned but the table body empty. Only rows with a
capture triggered it, which is why an empty log looked fine and the breakage
appeared as soon as any capture existed.

### How

- `cellHtml(m, key, loadingCaptureId)` gained a fourth parameter
  `pinningId` (same pattern as `loadingCaptureId`, which the original
  pin change should have followed).
- The single call site in `renderBody` passes it:
  `cellHtml(m, c.key, loadingCaptureId, pinningId)`.
- The click handler keeps using the closure variable — unchanged.

### Commands

- `go test ./internal/server/ -run 'TestUI|TestServe' -count=1` → ok
- `~/.bun/bin/bun build --no-bundle
  internal/server/ui_dist/js/components/activityTable.js` → parses (PATH bun
  shim is broken; use `~/.bun/bin/bun` directly)
- `aidc-scan` → semgrep + gitleaks clean

### Verification

`bun build --no-bundle` parses the module. `rg 'pinningId'` confirms the only
remaining uses are the new parameter, the closure declaration, and the click
handler. Manual check: load `#/activity` with ≥1 capture — rows render, View
opens the capture dialog, pin/unpin still disable their buttons while in
flight (busy state flows through the new parameter).

### Notes
Regression introduced by 8b143d3 (2026-09-06, pin Activity captures).

---

## 2026-09-09 — Sortable Stats page table (folded fork PR #19)

### What

Every column header on the Stats page (Model, Requests, Input/Output/Cached
Tokens, Avg Prompt/Gen Speed, Avg Duration, Last Used) is now clickable to
sort; clicking again toggles ascending/descending. Default remains
requests-descending, matching the previous server-side ordering. Sorting is
client-side over the rows already returned by `/api/metrics/stats`; ties break
by model name.

### Why

anantshri/llama-swap#18 ("the stats page table should be sortable") was
addressed by ai-anant's PR #19. That PR could not be applied as a patch: it was
written against the pre-rebase `stats.js` that fetched
`/api/metrics/activity?limit=999` and aggregated client-side (Maps of
`promptSpeeds` arrays, `toRow`/`compareRows` over aggregated buckets). This
fork's `stats.js` now consumes the server-aggregated `/api/metrics/stats`
payload (snake_case per-model rows), so the PR's *feature* was folded in and
its aggregation helpers dropped.

### How

- `internal/server/ui_dist/js/pages/stats.js`:
  - `<th>` headers gained `stats-th-sortable` + `data-sort` keys
    (`model`, `requests`, `inputTokens`, `outputTokens`, `cachedTokens`,
    `avgPromptSpeed`, `avgGenSpeed`, `avgDuration`, `lastTimestamp`) and a
    `.stats-sort-ind` indicator span — same pattern as `activityTable.js`.
  - `sortKey`/`sortOrder` state (default `requests`/`desc`);
    `sortValue()` maps the camelCase sort keys onto the snake_case server
    fields, with `null` speeds → `-1`, missing `last_used` → `0`, and
    `avgDuration` computed as `total_duration_ms / requests`;
    `compareRows()` applies direction and model-name tie-break;
    `renderSortIndicator()` shows ▲/▼ on the active column.
  - `renderTable` sorts a copy of `stats.models` before rendering (the
    server's array is left untouched) and an `thead` click handler toggles
    key/direction and re-renders.
- `internal/server/ui_dist/css/app.css`: `.stats-th-sortable`
  (pointer cursor + hover color) and `.stats-sort-ind(.active)`
  (dimmed 0.35 → active 1) matching `newpages.css`'s activity equivalents.

### Commands

- `curl -fsSL https://bun.sh/install | bash` (env had no JS engine; pmg shim
  needs the real bun on PATH)
- `bun build --no-bundle internal/server/ui_dist/js/pages/stats.js` → syntax OK
- `go test ./internal/server/` → ok
- `make test-dev` → all packages ok (staticcheck not installed here; no Go
  code changed)
- `aidc-scan` → semgrep + gitleaks clean

### Verification

`bun build --no-bundle` parses the module (equivalent of the PR's
`node --check`). `go test ./internal/server/` covers UI embedding/serving
(`ui_test.go`). Manual check: header click cycles desc → asc, indicator moves
with the active column, empty state still renders.

### Notes

Original PR: https://github.com/anantshri/llama-swap/pull/19 (cc7a865),
issue: https://github.com/anantshri/llama-swap/issues/18.

---

## 2026-09-06 — Pin Activity captures to the sqlite store

### What

The Activity page's Capture column now has a 📌 pin button next to View.
Pinning copies the zstd-compressed CBOR payload from the in-memory capture
cache into a new `pinned_captures` sqlite table, where it survives cache
eviction until the user deletes it by clicking the pinned badge (confirm
dialog). `GET /api/captures/{id}` falls back to the database, so pinned
captures stay viewable indefinitely; activity rows gained a `pinned` field and
`has_capture` now reports "in memory or pinned".

Capture sizing guidance documented alongside: the capture cache budgets
compressed bytes with FIFO eviction; a 6K-token sequence is ~24KB raw /
~3–6KB compressed, so `captureBuffer: 100` retains ~1000 recent captures.

### Why

Captures previously existed only in the fixed-size memory cache — on a busy
proxy a request/response could vanish within minutes, making the Activity
page's View button unreliable for postmortems. Users need a way to keep
specific sequences permanently without growing the memory budget.

### How

- `internal/store/migrations/00002_pinned_captures.sql`: `activity_id`
  (PK, mirrors `activity.id`), `ts_pinned`, `model_id`, `req_path`,
  `data BLOB` (same zstd+CBOR encoding as memory).
- `internal/store/store.go`: `InsertPinnedCapture` (INSERT OR REPLACE, so
  re-pinning refreshes), `GetPinnedCapture` (`sql.ErrNoRows` → not found),
  `DeletePinnedCapture` (no-op on unknown ID), `PinnedCaptureIDs` (full-set
  scan; the table only grows via explicit user action), `GetActivity`
  (single row via the MinID/MaxID filter), and orphan cleanup in
  `PruneActivity` (pins whose activity row was pruned are deleted — only
  reachable in in-memory stores).
- `internal/server/metrics.go`: `overlayCaptureState(ctx, entries)` now also
  loads the pinned-ID set; `Pinned` is set from it and `HasCapture` is true
  when the payload is reachable from either the memory cache or the DB.
- `internal/server/apigroup.go`:
  - `handleAPICapturePin` — compresses the in-memory capture, denormalizes
    `model_id` best-effort via `GetActivity` (a missing row must not block
    pinning), and inserts. 404 when the capture was evicted or captures are
    disabled.
  - `handleAPICaptureUnpin` — deletes the DB row; unpinning unknown IDs is a
    no-op success.
  - `handleAPICapture` — DB fallback (decompress) when the memory cache
    misses, before returning 404.
- `internal/server/server.go`: routes `POST/DELETE /api/captures/{id}/pin`
  behind the same `apiChain` (auth) as the other management endpoints.
- `internal/server/ui_dist/js/`: `api.js` gains `pinCapture`/`unpinCapture`;
  `activityTable.js` renders `View | 📌` in the capture column (grayscale
  until pinned, `window.confirm` before unpin), with a `pinningId` busy state
  and a `refresh()` after the operation so `has_capture`/`pinned` come back
  from the server.
- `internal/server/ui_dist/css/newpages.css`: `.activity-pin-btn` styles
  (actions wrapped in an inline-flex `span` — not the `<td>` — to avoid
  breaking table layout).

### Commands

- `gofmt -w internal/store internal/server`
- `go test -run 'TestStore_PinnedCaptures|TestStore_PruneActivity|TestServer_APICapturePinLifecycle|TestServer_HandleAPICapture' -v ./internal/store/ ./internal/server/` → all pass
- `make test-dev`, `make gosec`, `aidc-scan`, `make test-all` → clean

### Verification

- `TestStore_PinnedCaptures`: empty set initially, not-found reads, insert +
  replace-on-repin, delete + delete-unknown no-op, and file-backed
  persistence across close/reopen (migration 00002 applies on new DBs).
- `TestStore_PruneActivity` (extended): pins on pruned activity rows are
  removed; pins on kept rows survive.
- `TestServer_APICapturePinLifecycle`: pin from memory → clear the memory
  cache (eviction) → GET still returns the payload from the DB (base64
  `req_body` round-trips) → activity row shows `pinned`+`has_capture` →
  unpin → GET 404 and row clears. Pin on evicted capture → 404; non-numeric
  IDs → 400 on both verbs.

### Notes

- Pinning requires the capture to still be in memory (captures enabled,
  non-zero `captureBuffer`); once pinned, captures remain viewable even if
  `captureBuffer` is later reduced or set to 0.
- `req_body`/`resp_body` marshal as base64 in the capture JSON — assertions
  must match the encoded form.
- The memory cache is FIFO, not LRU; eviction order is insertion order.

---


## 2026-09-06 — Stats page aggregates server-side, no more 999-request cap

### What

The Stats page (`#/stats`) previously fetched `/api/metrics/activity?limit=999`
and reduced the rows client-side, so every total silently covered only the most
recent 999 requests. It now renders from `/api/metrics/stats`, whose aggregate
is computed in SQL over the **entire** activity log. The stats endpoint
(`store.ActivityStats`) gained `first_timestamp` / `last_timestamp` and a
per-model `models` breakdown; the UI markup is unchanged.

Related (not changed): request/response captures on the Activity page remain
bounded by the in-memory `captureBuffer` (MB) LRU — captures are never written
to sqlite, so operators wanting more retained captures should raise
`captureBuffer` in their config.yaml.

### Why

- `parseActivityLimit` (internal/server/apigroup.go) hard-caps the activity
  list endpoint at 999 rows, so any client-side aggregation had a 999 ceiling
  that was invisible to users and hit quickly on busy proxies.
- With a file-backed sqlite `store`, activity history is unbounded (pruning
  only runs for in-memory stores), so the full dataset is available for
  aggregation — it just wasn't being used.
- The 999-row fetch also shipped every row's full metadata to the browser only
  to throw most of it away; a single GROUP BY is cheaper on both ends.

### How

- `internal/store/store.go`:
  - New `ActivityModelStats` struct (`model`, `requests`, `input_tokens`,
    `output_tokens`, `cached_tokens`, `avg_prompt_speed`, `avg_gen_speed`,
    `total_duration_ms`, `last_used`). Average speeds are `*float64` — `null`
    when a model never reported that speed — so "no data" stays distinct
    from a real 0.
  - `ActivityStats` extended with `first_timestamp` / `last_timestamp`
    (`*time.Time`, `null` on an empty log) and `models`
    (always a non-nil JSON array, ordered by request count descending then
    model id for stable output).
  - `activityTimeRange`: `SELECT MIN(ts_created), MAX(ts_created)` over the
    same placeholder-built `where` clause.
  - `activityModelStats`: one `GROUP BY model_id` query with
    `AVG(CASE WHEN speed > 0 THEN speed END)` (zero values excluded, matching
    the prior client-side behavior), `SUM(CASE WHEN cache_tokens > 0 ...)`
    for cached tokens, and `MAX(ts_created)` per model.
- `internal/server/apigroup.go`: no handler change — `handleAPIActivityStats`
  already encodes the whole `store.ActivityStats`, so the new fields flow
  through automatically. Additive JSON only; the Activity page's
  `activityStats.js` (which reads `total_requests` + histograms) is unaffected.
- `internal/server/ui_dist/js/pages/stats.js`: `fetchMetrics`/`aggregate`
  replaced by `fetchStats`, which maps the endpoint's snake_case JSON onto the
  existing render functions. Speed formatting treats `null` as "—"; average
  duration still derives from `total_duration_ms / requests`. The 999-cap
  comment and `limit=999` fetch are gone.

### Commands

- `gofmt -w internal/store/store.go internal/store/store_test.go`
- `go test -v -run 'TestStore_ActivityStats|TestServer_APIMetricsStats' ./internal/store/ ./internal/server/` → all pass
- `go test -cover ./internal/store/` → new funcs `activityTimeRange` 90.9%,
  `activityModelStats` 88.9%; the uncovered branches in `ActivityStats` are the
  propagated SQL error returns (need driver fault injection)
- `make test-dev` → all packages ok (staticcheck binary not present in this
  container; `go vet` runs via `go test`)
- `make gosec` → 0 issues across GOOS linux/darwin/windows
- `aidc-scan` → semgrep/gitleaks/gosec clean
- `make test-all` → all packages ok (incl. long-running concurrency tests)

### Verification

- `TestStore_ActivityStatsPerModel` (new): multi-model fixtures assert totals,
  first/last timestamps, per-model rows with cached-token exclusion (negative
  `cache_tokens` ignored), zero-speed exclusion from averages (`m2` reports
  `null` speeds), ordering by request count, the `?model=` filter narrowing
  totals/time-range/models, and an empty store returning zero totals with
  `null` timestamps and an empty non-nil `models` array.
- `TestServer_APIMetricsStats` (extended): asserts the endpoint serializes the
  per-model breakdown (speed averages 20/30 t/s for the fixture, RFC3339
  `last_used` round-trip) and that the unfiltered request aggregates all
  models with correct `first_timestamp`/`last_timestamp`.

### Notes

- The two new `#nosec G202` markers in `internal/store/store.go` (same
  placeholder-built-`where` pattern as the existing ones) are recorded in
  `docs/gosec-suppressions.md` (G202 count 3 → 5, total 89 → 91), verified by
  `TestNosecLedgerInSync`.
- `parseActivityLimit`'s 1–999 bound remains for the Activity table's
  pagination; only the Stats page's dependence on it was removed.

---


## 2026-09-02 — Intel GPU architecture/model from PCI device ID

### What

Linux hardware detection now fills the `architecture` field (and, for Battlemage
discrete cards, `model`) for Intel GPUs. On an Intel Arc B-series host the
Hardware tab previously showed `Architecture: Not detected` and a generic
`Gpu N` for both the discrete card and the integrated GPU.

### Why

`detectDRMSysfs` (`internal/hw/detect_linux.go`) only ever set architecture for
AMD (ROCm/KFD gfx strings) and NVIDIA — there was no Intel code path. Intel also
leaves the `.../device/product_name` sysfs attribute empty, so `model` fell back
to the generic label. Intel encodes the GPU generation in the PCI device ID
(`.../device/device`, e.g. `0xe20b`), so it is derivable without extra tooling.

### How

- New `internal/hw/intel.go` (platform-neutral, so it is unit-testable without
  Linux and reusable by the Windows dxgi path later): `intelGPU(deviceID uint16)`
  looks up a curated `map[uint16]string` (architecture) plus a small
  `map[uint16]string` (marketing model). IDs are grouped by platform with the
  source cited (kernel `include/drm/intel/pciids.h` `INTEL_*_IDS` macros + Mesa
  chipset tables). Coverage: DG1, Alchemist/DG2 + ATS-M, Battlemage/BMG G21, and
  integrated Tiger/Rocket/Alder/Meteor/Arrow/Lunar Lake. Unknown IDs return
  `ok=false`, leaving the field "Not detected" rather than guessing.
- Models are only assigned where a die maps unambiguously to one product name:
  Battlemage `0xE20B`→Arc B580, `0xE20C`→Arc B570, `0xE211`→Arc Pro B50,
  `0xE212`→Arc Pro B60. Alchemist dies and integrated parts (one die → many SKUs)
  get architecture only.
- `detectDRMSysfs` reads `.../device/device`, parses the hex ID as a `uint16`
  (`strconv.ParseUint(_, 16, 16)`, so the `uint16` conversion is bounded — no
  gosec G115), and when the vendor is Intel sets `Architecture` and falls back to
  the table model only when `product_name` is empty.
- No type/schema/UI change: `Architecture` and `Model` are already `*string` on
  `Accelerator` with no enum validation, and `hardware.js` already renders both.

### Commands

- `gofmt -w internal/hw/intel.go internal/hw/intel_test.go internal/hw/detect_linux.go`
- `go test -v -run TestIntelGPU ./internal/hw/` → 5 passed
- `make test-dev` → all packages ok, staticcheck clean
- `make gosec` → 0 issues across linux/darwin/windows
- `aidc-scan` → semgrep/gitleaks/gosec clean

### Verification

Unit tests (`internal/hw/intel_test.go`) cover discrete hits with model,
Battlemage/Alchemist architecture-only hits, one ID per integrated platform, and
unknown/boundary IDs (`0x4904`, `0x490A`, `0xE201`, `0xE224`, `0x56C3`, `0x0000`,
`0xFFFF`) that must miss. Real-hardware confirmation on the reporter's B-series
box is pending (should read `Architecture: Battlemage` for the `xe` card).

### Notes

- The table needs an occasional refresh as Intel ships new device IDs; the
  per-group source citations make that a copy-from-header task.
- Separate, still-open bug (not addressed here): the `xe` driver reports VRAM at
  `device/tile0/vram0/total_bytes`, not the amdgpu-only `mem_info_vram_total`, so
  discrete Intel VRAM still shows "Shared System".

## 2026-09-02 — Apple GPU Metal driver detection on recent macOS

### What

On an Apple M4 Max the Hardware tab showed `Driver: Not detected`. It now reads
`Metal 4` (name "Metal" + family version "4"). Architecture ("Apple M4"), Model
("Apple M4 Max") and unified memory were already correct; Power Limit stays "Not
detected" because Apple Silicon does not expose a per-GPU power cap.

### Why

`parseSystemProfiler` (`internal/hw/detect_darwin.go`) only set the driver when
`spdisplays_metal` / `spdisplays_metal_support` were present. Recent macOS
(Sequoia / macOS 26 on M4) reports Metal support under the renamed key
`spdisplays_mtlgpufamilysupport` with value `spdisplays_metal4`, which the old
lookup missed — confirmed from the machine's `system_profiler -json
SPDisplaysDataType` output.

### How

- New `internal/hw/apple.go` (platform-neutral, so it is unit-testable on Linux
  like `intel.go`): `metalFamilyKeys` lists all known key spellings newest-first
  (`spdisplays_mtlgpufamilysupport`, `spdisplays_metalfamily`,
  `spdisplays_metal_support`, `spdisplays_metal`) and `metalVersion(value)`
  extracts the family number via `(?i)metal\s*([0-9]+)` (`spdisplays_metal4`→"4",
  legacy `spdisplays_supported`→"").
- `detect_darwin.go` now resolves the value via `firstMapString(display,
  metalFamilyKeys...)` and sets `Driver{Name:"Metal", Version:metalVersion(...)}`;
  `nonEmptyStringPtr` keeps Version nil when the value has no number, so legacy
  values still render just "Metal".

### Commands

- `gofmt -w internal/hw/apple.go internal/hw/apple_test.go internal/hw/detect_darwin.go internal/hw/hardware_darwin_test.go`
- `go test -run 'TestMetalVersion|TestIntelGPU' ./internal/hw/` → pass
- `GOOS=darwin go vet ./internal/hw/` → clean (darwin tests can't execute on the
  Linux build host)
- `make gosec` → 0 issues across linux/darwin/windows; `aidc-scan` clean

### Verification

`TestMetalVersion` (neutral, runs on Linux) covers the metal4/metal3/legacy/empty
cases. `TestHardware_DarwinMetalDriverFamily` (darwin build tag) drives
`parseSystemProfiler` with the real M4 Max JSON and asserts `Metal`/`4`; it is
compile+vet-checked here and runs on macOS CI.

### Notes

- Architecture is intentionally the family ("Apple M4"), with the variant in
  Model ("Apple M4 Max"); left unchanged.
- Power Limit is not exposed for Apple Silicon GPUs — no fix possible from
  `system_profiler`.

## 2026-09-02 — Fix dead close buttons in the activity capture dialog

### What

On `/activity`, opening an entry's capture ("View") shows a modal whose close
controls (`×` in the header, `Close` in the footer) did nothing. The dialog
could only be dismissed via Escape or a backdrop click.

### Why

`captureDialog.js`'s `render()` produced two `[data-close]` buttons but wired
the click handler with `dlg.querySelector("[data-close]")`, which returns only
the first match. Depending on the branch, one button — or, in the
capture-not-found path, both — ended up without a handler.

### How

Changed the single `querySelector` bind to
`dlg.querySelectorAll("[data-close]").forEach(...)` so every close button in the
rendered dialog gets the `close` handler.

```diff
-    dlg.querySelector("[data-close]")?.addEventListener("click", close);
+    dlg.querySelectorAll("[data-close]").forEach((btn) => btn.addEventListener("click", close));
```

### Commands

- `aidc-scan` → semgrep + gitleaks clean; all language scanners skipped (only
  a hand-authored JS file under `internal/server/ui_dist/` changed, no build
  step).

### Verification

Reviewed the rendered markup: both the header `×` and footer `Close` now match
the `[data-close]` selector and receive the handler.

### Notes

The web UI under `internal/server/ui_dist/` is vanilla ES-module JS served
directly with no build step, so no rebuild was required.

---

## 2026-09-02 — Fix `GOOS=windows gosec` build failure in vllm-wrapper

### What

`make gosec` failed its `GOOS=windows` pass — not on a finding, but on a compile
error: `cmd/vllm-wrapper/main.go:233:21: undefined: syscall.Kill`.

### Why

`syscall.Kill` is only defined on Unix-like platforms. The `sleep` subcommand
used it to send `SIGTERM` to the serve proxy PID after vLLM enters sleep mode.
Windows has no `syscall.Kill`, so the package would not compile under
`GOOS=windows`, and gosec aborts the whole target when a package fails to build.
(`syscall.SIGTERM` in the signal-handling path is fine — that constant is defined
on Windows; only `Kill` is missing.)

### How

Extracted the stop call behind a small `stopProcess(pid int) error` helper split
across build-tagged files:

- `cmd/vllm-wrapper/stop_unix.go` (`//go:build !windows`) → `syscall.Kill(pid, syscall.SIGTERM)`
  (unchanged graceful behavior on Linux/macOS).
- `cmd/vllm-wrapper/stop_windows.go` (`//go:build windows`) → `os.FindProcess(pid).Kill()`
  (Windows has no SIGTERM). This wrapper targets Linux/systemd deployments; the
  Windows build exists only to keep cross-compilation and gosec green.

`main.go` line 233 now calls `stopProcess(stopPID)`.

### Commands

- `GOOS=windows go build ./cmd/vllm-wrapper/` → ok
- `GOOS=linux go build ./cmd/vllm-wrapper/` → ok
- `go test ./cmd/vllm-wrapper/` → 5 passed
- `make gosec` → linux/darwin/windows all report `Issues: 0`, no build errors
- `aidc-scan` → clean

### Notes

Behavior on the primary Linux path is identical (still `SIGTERM`). The Windows
variant is a hard kill because the platform offers no graceful-termination
signal; acceptable given the wrapper is not deployed on Windows.

---

## 2026-09-02 — Fix TestDirWatcher_MissingDirRecovers Windows CI flake

### What

Windows CI (`make test-all`) failed:

```
--- FAIL: TestDirWatcher_MissingDirRecovers (0.05s)
    dirwatcher_test.go:147: Received unexpected error:
      unlinkat C:\...\TestDirWatcher_MissingDirRecovers.../001:
      The process cannot access the file because it is being used by another process.
```

### Why

The test removes the watched directory *while the `DirWatcher` goroutine is
running* (by design — it verifies the watcher survives a disappearing dir). The
watcher polls every 25 ms via `os.ReadDir`, which briefly holds an open handle
on the directory. Windows refuses to unlink a path another handle has open
(no `FILE_SHARE_DELETE`), so when the test's `os.RemoveAll(dir)` lands in the
same instant as a poll's `ReadDir`, it returns a sharing violation. POSIX
`unlinkat` has no such restriction, so linux/darwin never hit it.

### How

Added a `removeDirWithRetry` test helper that retries `os.RemoveAll` up to 50×
with a 10 ms backoff (≤500 ms, 20× the poll interval) and used it at the mid-run
removal site. The watcher's handle is only held for the microseconds of a
`ReadDir` call, so a retry quickly finds a gap. First attempt succeeds on
non-Windows, so behavior there is unchanged. Test-only; the watcher itself
already handles a missing directory correctly (`scanDir` returns
`exists=false`).

Other removals in the watcher tests operate on single files, not the directory,
so they don't hold the directory handle that `ReadDir` does and were left as-is.

### Commands

- `gofmt -w internal/watcher/dirwatcher_test.go`
- `GOOS=windows go vet ./internal/watcher/` → ok
- `go test -run TestDirWatcher -count=3 ./internal/watcher/` → 24 pass
- `go test ./internal/watcher/` → pass

### Notes

Could not reproduce on the linux dev host (POSIX semantics); the fix targets the
exact Windows error and is a no-op cost on other platforms.

---

## 2026-09-02 — Fix TTL_IgnoresWebsocket deadlock (fork feature collision)

### What

`TestProcessCommand_TTL_IgnoresWebsocket` (`internal/process`) intermittently
deadlocked in CI, tripping the 10-minute test timeout and failing `make
test-all` / `make test-dev`. The trace showed a `panic: close of closed channel`
at `process_command_test.go:907` and a `httptest.Server blocked in Close` on an
active connection.

### Why

A collision between two independently-pulled features:

- The test (upstream PR #1002) uses a mock upstream that treats *any non-`/health`
  request* as "the websocket": it `close(websocketStarted)`s and then blocks on
  `<-releaseWebsocket`.
- The fork's dynamic-reasoning capability (upstream PR #915) added a `/props`
  reasoning-budget probe in `doStart` (`upstreamSupportsThinkingBudget`, fired
  when the command has no fixed budget — which the test's `simple-responder`
  does not).

At startup the `/props` probe hit the mock's non-`/health` branch, closing
`websocketStarted` early and leaving a mock handler goroutine parked on
`<-releaseWebsocket`. Then the test's real websocket request called
`close(websocketStarted)` again → `close of closed channel` panic (recovered by
`net/http`, but it severed the proxied response → `unexpected EOF` → the request
returned early). The test then failed at line 942
(`websocket request completed before it was released`) via `t.Fatal`, which
skipped `close(releaseWebsocket)`; the `t.Cleanup` `mock.Close()` then blocked
forever on the still-parked `/props` goroutine → 10-minute timeout.

### How

Changed the mock upstream to block only on the *actual* websocket upgrade,
answering every startup probe (`/health`, `/props`, anything else) with `200`
immediately — mirroring production's `swaputil.IsWebSocketUpgrade` check:

```go
if !swaputil.IsWebSocketUpgrade(r) {
    w.WriteHeader(http.StatusOK)
    return
}
close(websocketStarted)
<-releaseWebsocket
w.WriteHeader(http.StatusOK)
```

The `/props` probe now gets an empty-body `200` (`build_info` absent →
`reasoningDynamic=false`), so it no longer parks a goroutine, and only the real
`/socket` upgrade drives the block-until-released sequence the test asserts on.
Test-only change; no production behavior touched.

### Commands

- `make simple-responder` (test needs the helper binary)
- `go test -v -run TestProcessCommand_TTL_IgnoresWebsocket -count=5 ./internal/process/` → 5/5 pass
- `go test ./internal/process/` → 46 pass (was a 600s timeout)
- `make test-all` → all packages `ok`
- `gofmt -w internal/process/process_command_test.go`; `aidc-scan` → clean

### Notes

Root cause is the fork carrying both upstream PR #1002 (the test) and PR #915
(the `/props` probe) that upstream did not have to reconcile against each other.
The fix hardens the test's mock so any future startup probe is tolerated too.

---

## 2026-09-02 — Suppress DXGI COM interop gosec false positives (Windows)

### What

CI `gosec` (pinned to `v2.26.1` in `.github/workflows/gosec.yml`) reported 12
`GOOS=windows` findings in `internal/hw/dxgi_windows.go` — 5×G115 (integer
overflow) and 7×G103 (`unsafe.Pointer`). The local `make gosec` uses an older
`gosec` (`dev`) that predates the G115 rule, so these were invisible locally.

### Why

Both classes are false positives inherent to DXGI COM interop:

- **G115 (HRESULT/LUID):** an `HRESULT` is a 32-bit status code returned from a
  syscall as `uintptr`. Truncating it to `uint32`/`int32` and testing the sign
  bit is the documented Win32 `SUCCEEDED`/`FAILED` semantics, not an overflow.
  The `luid:%08x` identity likewise reinterprets the fixed 32-bit `AdapterLUID`
  ABI field for display.
- **G103 (`unsafe.Pointer`):** mandatory to pass the COM factory/adapter vtable
  pointers and `DXGI_ADAPTER_DESC` struct across the `syscall.SyscallN` /
  `LazyProc.Call` boundary. Same by-design verdict as the existing
  `pdh_windows.go` / `d3dkmt_windows.go` sites.

### How

Added inline `// #nosec G115 -- …` / `// #nosec G103 -- …` markers at the exact
flagged lines (4 G115 markers — one covers the two conversions on the
`hresultFailed` line — and 7 G103 markers), matching the established style. No
code was restructured to dodge the scanner. Updated the audit ledger
`docs/gosec-suppressions.md`: summary totals (G115 25→29, G103 20→27, total
78→89) and the G115/G103 section prose to name `dxgi_windows.go`. The
`TestNosecLedgerInSync` guard enforces the marker/ledger counts stay in sync.

### Commands

- `go install github.com/securego/gosec/v2/cmd/gosec@v2.26.1` (match CI)
- `GOOS=windows gosec ./internal/hw/` → `Issues: 0`
- `GOOS={linux,darwin,windows} gosec ./...` → all `Issues: 0`, no build errors
- `GOOS=windows go build ./internal/hw/` → ok
- `gofmt -w internal/hw/dxgi_windows.go`
- `go test ./internal/audit/` → `TestNosecLedgerInSync` passes
- `aidc-scan` → clean

### Notes

`make gosec` locally still runs the `dev` gosec, which under-reports vs CI. The
verification above installed the CI-pinned `v2.26.1` explicitly to reproduce and
confirm the fix. Consider pinning the same version in the Makefile as a
follow-up so local and CI agree.

---

## 2026-09-02 — Maximal upstream integration (re-established on upstream `7a14664`)

### What

Rebuilt the fork on top of upstream `7a14664` (2026-08-31) instead of merging 96
divergent upstream commits into a heavily-rewritten tree. Upstream's new
scheduler, selectors, profiles, peer namespaces, `internal/matrix`,
`internal/hw`, ComfyUI, sqlite `internal/store`, and docagent/mcptools are
inherited natively; the fork's differentiators (Anthropic `apiconv`, Ollama
compat, vanilla `ui_dist` UI, passthrough config, gosec hardening, guardrails)
were re-applied on top as a curated patch series.

### Why

A straight merge was infeasible: nearly every upstream commit collided with the
files the fork rewrote (`server.go` routes, config, router), and upstream's
naming refactor (#1003) touched symbols referenced throughout the fork.

### How / verification

Phase-by-phase, each verified with `go build ./...` + targeted `go test` before
advancing; full `go test ./internal/...` green (20 packages). Adopted upstream's
sqlite store (dropped the file-based metrics store). See the session log
`logs/2026-09-02-upstream-max-integration.md` for the per-phase diff, commands,
and the gosec baseline/oracle.

### Notes

- Selectors/profiles/capabilities are **API-only** on this branch (the vanilla
  UI has no screens for them yet) — deferred follow-up.
- The `/stats` page aggregates over the most recent ≤999 activity rows
  (server-side limit) rather than all-time — deferred rewire onto
  `/api/metrics/stats`.

---

## 2026-07-04 — Router swap deadlock on TTL unload race (+ failed-start variant, TTL first-tick unload)

### What

Fixed a permanent whole-router deadlock in the swap path and two adjacent
defects in the process state machine:

1. A request arriving while its target model was mid-TTL-unload
   (`StateStopping`) wedged the router forever.
2. A failed model start (crash on load, health-check timeout) had roughly
   even odds of wedging the router the same way, depending on channel
   receive ordering.
3. A model reloaded after an idle gap longer than its `ttl` inherited a
   stale idle timestamp and could be unloaded again by the TTL goroutine's
   first 1-second tick, before the request that triggered the reload was
   served.

Changed files: `internal/process/process.go`,
`internal/process/process_command.go`, `internal/router/base.go`, tests in
`internal/process/process_command_test.go`, `internal/router/helpers_test.go`.

### Why (incident)

2026-07-04, production host "bigdumbo": `gemma4-31b-mtp` (ttl 600) hit its
TTL at 05:53:30 IST; an opencode request for the same model arrived ~100 ms
later. From that moment every `/v1/chat/completions` request — for any model
— hung until client timeout and was logged as `200` with a 0-byte body
(`metrics: empty body, recording minimal metrics`), `/running` returned
`[]`, and the GPU sat idle with no upstream processes. The client's 60-min
timeout + instant retry produced an hourly recurrence until the service was
restarted. Ops-side RCA log:
`machine-config/logs/bigdumbo/2026-07-04-llama-swap-ttl-swap-wedge-rca-fix.md`.

### Root cause

`baseRouter.doSwap` composed three non-atomic process operations:

```go
if target.State() == process.StateStopped {   // snapshot
    go func() { target.Run(timeout) }()       // maybe start
}
err := target.WaitReady(b.shutdownCtx)        // wait
```

During a TTL unload the snapshot observes `StateStopping`, so `Run()` is
skipped; the `WaitReady` send then pends while `run()` is inside its
`stopCh` case and is only received after the transition to `StateStopped`,
where it was appended to a parked-waiter list (`readyWaiters`). Parked
waiters were only woken by a future `Run()` resolution — and the only
`Run()` caller was the very `doSwap` that had already declined to call it.
The swap goroutine therefore never reported `swapDone`; its entry in the
router's `active` map never cleared; same-model requests joined the dead
swap and requests for other models queued behind it via eviction collision.

The failed-start variant is the same parking defect with a different
trigger: `go Run()` and `WaitReady()` race to `run()`'s select; when `runCh`
is received first and the start fails, the failure notification fires while
the `WaitReady` send is still blocked on the channel — it parks afterwards,
unwakeable.

Key insight: **no notify-on-transition scheme can fix this** — a sender
still blocked on the channel when the transition fires always parks after
the notification. The parked-waiter state itself had to go.

### How

- `internal/process/process_command.go`:
  - `runReq` gained a buffered `ready chan error`. `run()` answers it at
    every start resolution: success (`nil`), start failure, stop-during-
    start (`ErrStartAborted`), parent-context shutdown. A `runReq` received
    while already `StateReady` answers `ready` with `nil` (ensure semantics:
    already-ready is success, not a conflict).
  - New `EnsureReady(ctx, timeout)` sends that request and waits on `ready`.
    Because the start decision happens inside `run()` against live state, a
    request that pends during an in-flight Stop is received afterwards at
    `StateStopped` and simply starts the process.
  - `WaitReady` answers immediately from current state — `nil` when ready,
    shutdown error, or wraps the new `ErrNotStarted` sentinel. The
    `readyWaiters`/`notifyWaiters` machinery is deleted. (In the main select
    the state is only ever `Stopped` or `Ready`; sends made while a start or
    stop is resolving pend on the channel and get the post-resolution
    answer.)
  - `lastUse` is set to now on successful start — becoming ready counts as
    use for the TTL idle clock.
  - `case <-cmdDone:` (unexpected upstream exit) logs at Warn when no `Run`
    caller is parked; with the router on `EnsureReady`, nothing else would
    surface it.
  - `Run` keeps its contract (blocks until termination) for API
    compatibility; `EnsureReady` callers do not park a termination response.
- `internal/router/base.go`: `doSwap` stops evictions as before, then calls
  `b.processes[modelID].EnsureReady(b.shutdownCtx, timeout)` and reports the
  result on `swapDoneCh`. Failed swaps now propagate a real error to every
  waiter (`SendError`) instead of hanging them.
- `internal/process/process.go`: interface gains `EnsureReady`; `WaitReady`
  contract documented as fail-fast.
- Tests: router `fakeProcess` implements `EnsureReady` (preserving the
  `runCalls`/`runStarted`/`readyCh` hooks existing tests observe);
  `runAsync` helper retries `ErrNotStarted` while its `Run` goroutine
  registers.

### Verification

Toolchain: go 1.26.4 darwin/arm64; `make simple-responder` prebuilt.

```
go test -race -count=1 ./internal/process/    20 passed
go test -race -count=1 ./internal/router/    102 passed
GOOS=linux GOARCH=amd64 go build ./...       OK
make gosec                                   0 issues (73 files, 3 GOOS)
gofmt / go vet                               clean
```

New regression tests (`internal/process/process_command_test.go`):

- `TestProcessCommand_EnsureReadyDuringStop` — reproduces the incident: an
  upstream started with `-ignore-sig-term` holds `run()` in its stop case
  for a ~1.5 s graceful window; `EnsureReady` issued mid-stop rode it out
  and had the model restarted and serving in 1.74 s. Pre-fix behaviour:
  parked forever.
- `TestProcessCommand_EnsureReadyStartFailure` — failing command reports an
  error promptly (pre-fix: ~50 % permanent park).
- `TestProcessCommand_EnsureReady` — start + ready + idempotent re-call.
- `TestProcessCommand_WaitReadyNotStarted` — fail-fast `ErrNotStarted`.
- `TestProcessCommand_StartResetsLastUse` — TTL idle clock reset on start.

Known flake (pre-existing, unrelated): under whole-repo parallel load the
bash-wrapper tests `TestProcessCommand_StopForkingWrapper` /
`TestProcessCommand_StopHonorsGracefulTimeout` can miss their 3 s startup
budgets; verified identical on the unpatched tree and 3/3 passes in
isolation.

### Notes

- The two semgrep findings on the touched files are the long-standing,
  documented G204 subprocess sites (`docs/gosec-suppressions.md`) — running
  operator-configured model commands is llama-swap's purpose; untouched by
  this change.
- Candidate for upstreaming: upstream `mostlygeek/llama-swap` (post-#790
  backend, divergence baseline `ccfba0d`) contains the same
  snapshot+`Run`+`WaitReady` composition in `doSwap` and the same parking
  `WaitReady`, so the deadlock class applies there too.
