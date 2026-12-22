# 2026-12-20/21 — Upstream catch-up session: 232-commit survey, blocks 1–4 landed

## Symptom

Fork was 232 upstream commits behind `mostlygeek/main` (v257 → v285, Sep–Dec
2026). ~40 of them were already ported by earlier hand-merge batches; ~192
needed triage. 58 upstream PRs open, several already superseded by fork ports.

## Diagnosis / survey

Categorized all 192 unported commits by cluster and effort. Big subsystems
deferred to their own sessions by user decision:

- auth chain + API-key sign-in (~8k lines, upstream #1420→#1510)
- perf pluggable-monitors rewrite (~13k lines, #1382 + #1158)
- sqlite store refactor + persisted captures (~5k, #1122/#1294/#1486)
- usage-package refactor + new metric upstreams (#1292 etc.)

UI small wins (embeddings tab, image paste, cache-hit rate, GPU power limits)
scheduled as their own block; kubeswap intentionally not carried (README
policy); upstream changelog/release tooling, svg-generator, evals skipped.

## Change — Block 1 (committed by user, signed)

Config validation hardening (#1358 #1425 #1447 #1454 #1457 #1462 + PRs
#1459 #1461) and secret redaction (#1445 #1446 + PR #1465). 12 new tests.
Commit: `config: harden validation and redaction …`.

## Change — Block 2 (this session, uncommitted → user signs)

Ports: #1443 #1438 #1409 (swaputil), #1354 (filters), #1319 (1xx in
recorders), #1389 (preload by process state), #1419 (idle evictions —
`Swapper` interface takes `inFlight`), #1494 (credential stripping:
`disablePassthroughAuth` / `enablePassthroughAuth`), #1444 (listenURL),
#1504 (wol-proxy `-broadcast`), PR #1512 (`-print-config` + redaction
rewrite), PR #1463 (zlib deflate), PR #1231 (wall-clock prompt-rate
fallback), PR #1475 (abort grace timeouts), PR #1496 (preload ordering +
`finalizeReload`), PR #1050 (`make native`).

Adaptations to fork architecture:

- #1512: upstream's auth-hooks pre-check dropped (no auth subsystem here);
  store API differences in tests (`store.New` vs `sqlite.New`).
- #1496: same store adaptation; `server.New` fork signature.
- #1494: upstream wrapped `ReverseProxy.Director`; semgrep
  `reverseproxy-director` flagged it. Converted to `Rewrite` and restored
  exact Director-era outbound behavior explicitly (Rewrite mode strips
  inbound X-Forwarded-* / Forwarded before the hook runs — the naive port's
  prior-XFF read from `pr.Out` was dead code; fresh-eyes review caught it).
- #1319: fork has no `deferredUpgradeWriter`; four writers guarded instead.

## Commands

    go build ./... && go vet ./...
    go test -short ./...          # 26 packages green
    GOOS={linux,darwin,windows} gosec ./...   # 0 issues
    aidc-scan                     # semgrep+gosec clean; gitleaks = upstream-history only
    gitleaks detect --no-git      # working tree clean

## Verification

- Fresh-eyes subagent review of the full diff (6 findings, all fixed):
  M1 XFF parity dead code → explicit In→Out copy of XFF/XFH/XFP/Forwarded;
  M2 stray `llama-swap`/`wol-proxy` binaries at repo root → removed;
  L1 `, nil` msgAndArgs debris in program_orphans_test → dropped;
  L2 helper listen retry (2s) against port-steal flake → added;
  L3 vacuous `got == nil` guard in DisablePassthroughAuth → added;
  L4 changelog wording on peer-default change → corrected.
- gosec ledger updated (G104 ×1: best-effort `MultipartForm.RemoveAll()` in
  defer); `TestNosecLedgerInSync` green.
- Review record: `aidc-review-record` binary not present in this container
  (only aidc-scan/aidc-ci); outcome recorded here.

## Notes

- User workflow: blocks end with `git add -A; git commit -S -F- <<EOF …`;
  user signs and pushes (SSH key only on their side). No `Signed-off-by`
  trailers (user directive).
- gitleaks findings during `aidc-scan` come from upstream's fetched history
  (dummy test secrets in upstream commits `0ac22ea` and one newer); flagged
  to user, not actionable in this fork.
- Next blocks: 3 = PR features #1301 (on_unload.restore + NoEvict), #1253
  (busyCheck), #924 (Open WebUI unload), #738 (disabled models); 4 = usage
  package + metric upstreams (#1292, #1393, #1399, #1377, #1369, #1288);
  5 = UI small wins; 6+ = big subsystems one per session; README/docs pass
  at the end.

## Block 3 addendum (same session, 2026-12-20)

- PR #1301 (on_unload.restore + NoEvict admission) fully ported; pause
  trigger omitted (fork has no #1273). PR #738 (disabled models) redesigned
  for internal/router+internal/process (upstream PR targeted the old proxy/
  package). PR #924 verified already ported. PR #1253 deferred to Block 4.
- README refreshed (point 5): port status through v285-era main,
  "Intentionally not carried" section, new features, reliability-fix list.
- Fresh-eyes review found 6 issues, all fixed — most notably **H1**: the
  disabled-model 403 lived in ProcessCommand.ServeHTTP which runs only
  *after* a successful swap, so a disabled request would first evict loaded
  siblings. Moved to a gate in baseRouter.ServeHTTP before swap machinery +
  regression test. Also: tailcat exposure leak (M3), Stop() state restore
  (L4), reload-seeded spurious restore pass (L6 — restorer now armed in
  StartPreload with a CAS), restore-test sleep race (M2), detail-page
  button (L5).
- New working-tree gitleaks findings from edited blobs (doc placeholder
  nodekey + upstream's fake AIza test fixture) allowlisted by fingerprint in
  .gitleaksignore; `gitleaks detect --no-git` now clean.
- Gates: `go test -short ./...` green (26 pkgs), vet clean, gosec 0 on
  linux/darwin/windows, semgrep clean, aidc-scan otherwise clean.
  Review record: aidc-review-record binary absent in this container; the
  outcome is recorded here and in DETAILED_CHANGELOG batch-3.

## Block 4 addendum (2026-12-21)

- PR #1253 busyCheck ported end-to-end: config validation, per-process
  poller (kick/generation protocol, hold window, failure fallback), TTL
  skip, scheduler evictsBusy + OnBusyTick retry, router busyTick, docs
  (schema/example/ComfyUI guide/README), gosec ledger G118 ×2.
- Fresh-eyes review: M1 changelog gaps (fixed), L1 matrix keepsBusy
  limitation (documented, matches upstream), L2 probe-timeout test (added;
  its first version deadlocked in cleanup ordering — fixed by unblocking
  before Close), L3 wall-clock note (accepted, consistent with TTL).
- Record: aidc-review-record binary absent; outcome recorded here and in
  DETAILED_CHANGELOG batch-4.

## Block 5 addendum (2026-12-21)

- Metric upstream values ported into the inline parser instead of the
  usage package: FastFlowLM rates (#1369), Hipfire timings (#1288),
  1Cat-vLLM phase durations (#1377), audio non-JSON skip (#1393);
  #1399 verified already-correct. The `internal/server/usage` extraction
  itself stays coupled to the sqlite hard session (#1292 needs store
  fields, internal/hint, capcompat service rework).
- Found + fixed a latent clobbering bug: the llama-server timings reader
  zeroed token counts for ANY top-level timings object — now gated on
  llama-server shape.
- capcompat: hipfire + fastflowlm probers (owned_by match; FastFlowLM
  matches even without context length in the listing).
- Fresh-eyes review: M1 README wording (fixed), M2 hasJSONBody leniency
  documented accurately + debug line gains content-type/path via
  mp.debugf (fixed), M3 guard tests added (hipfire null/negative, FLM
  zero/null/negative, foreign-timings shape gate, 1cat fully-cached
  clamp, hasJSONBody unit cases, FLM no-context fixture — fixed two test
  bugs of mine: wrong expectation and int/int64 mismatch), L4 doc-comment
  misplacement (fixed), L5 nil-logger debug path (fixed), L6 1cat
  negative-rate clamp (fixed, upstream parity hardening).
- Gates green: 26 pkgs short tests, vet, gosec ×3, semgrep clean,
  working-tree gitleaks clean. Record: aidc-review-record binary absent;
  outcome here + DETAILED_CHANGELOG batch-5.

## Block 6 addendum (2026-12-21) — the store hard session

- Store architecture ported: internal/store = contracts, internal/store/sqlite
  = upstream backend (verbatim + fork pins/Stats/Get extensions), captures
  persisted with string IDs, migration chain reconciled (fork 1-5 kept,
  upstream 4-10 as 6-12, pins 13), legacy import server-side.
- Fresh-eyes review caught THREE data-loss bugs (H1 prune deleting pinned
  captures below cutoff + size-accounting corruption, H2 unconditional
  activity pruning truncating disk history, H3 legacy-pins import losses)
  — all fixed with regression tests, plus M4 import test suite, M5 bounded
  capture reads, L6 video task backfill, L7 UTC timestamps, L8 reload-path
  import.
- gosec ledger: G202 ×8 (sqlite backend placeholder-built queries +
  prune batch delete), G104 ×14 (upstream error-path closes), G202 ×5
  retired with the old store.go.
- The usage-package parser extraction (#1292) is now unblocked and queued
  next; activity graphs (#1435) and capture deletion (#1431) arrive on this
  foundation too.

## Block 7 addendum (2026-12-21) — usage package extraction

- internal/server/usage ported verbatim (15 extractors, 295 upstream tests)
  replacing the inline parser; record() resolves upstream via hint →
  capcompat memo (memoEntry.upstream added after review caught a
  per-request store read); fork #1231 wall-clock fallback preserved as a
  post-extract step with uncached-token numerator; dead parse layer
  (~300 lines) and parse-level tests removed (superseded by the 295).
- Fresh-eyes review: M1 memo bypass (fixed), M2 dead hasJSONBody (fixed),
  L1-L4 cleanup (fixed).
- Remaining upstream deltas: auth chain session, perf rewrite session,
  realtime/capacity-router/peer-catalog features, activity graphs UI.

## Block 8 addendum (2026-12-21) — the auth hard session

- internal/auth + grant ported verbatim (109 upstream tests); config
  auth/grants/ui.session blocks with validation and redaction; server
  route table with grant mapping; UI session sign-in/probe/renew/sign-out
  with rate limiting; vanilla-UI sign-in gate (uiAuth.js + signinGate.js,
  global fetch interceptor so no call-site changes); -validate builds
  hooks; legacy apiKeys converts via EffectiveAuth (behavior unchanged).
- gosec ledger: G115 ×36, G124 ×3, G407 ×1, G304 ×12 added/updated with
  reasons (ui_auth seal round-trips, computed cookie attributes, nil-nonce
  AES-GCM, authFile read).
- Gates green: 31 pkgs short tests, vet, gosec ×3, semgrep clean, gitleaks
  working-tree clean.
- Remaining: activity graphs UI (#1435), capture deletion port,
  usage rebase nits, #1506 session polish, upstream perf UI follow-ups
  (fork keeps legacy adapter contract).

## Block 13 addendum (2026-12-22) — realtime + grant-aware listing

- Realtime ported verbatim (realtime.go/realtime_defer.go/tests); fork
  adaptation: responseBodyCopier.Hijack upgraded to mark 101 + swap in
  realtimeConn (fork's older Hijack did neither — the e2e activity-row test
  caught it).
- /v1/models filters by grants (modelNameGranted/grantedModelID); profile
  pin block gained the grant check upstream has.
- route_table_test fork addenda (ollama-compat, captures pin, PWA assets,
  pricing, legacy unload alias); upstream-only entries removed with notes
  (metrics overview/diagnostics → #1435, capture delete deferred, "/ui"
  not registered).
- Hand-built test server now sets uiSessions (nil-pointer in sign-in
  subtest); tailcat helper rebuilds authHooks like upstream.
- Windows gosec debt fixed in d3dkmt/pdh monitors (15 per-line #nosec
  markers, ledger G103 x23 / G104 x22 / G115 x22 + new G401/G505 sections);
  .gitleaksignore fingerprints added for ported fixtures + upstream-history
  commits; aidc-scan fully clean.
- Fresh-eyes review (ses_d64aeb451ffe05mnAnoakhlmSB): M1 fixed — ported
  upstream's realtime_defer_test.go (8 deferred-path tests: session.update
  naming, unknown model, timeout, ping/close answers, disconnect cancel,
  non-reader ping; all pass) plus a .gitleaksignore fingerprint for its
  RFC 6455 sample key. M2 (MarkStatus(101) before the deferred wait)
  and L2 (plain GET /v1/realtime unmetered) verified port-faithful against
  upstream's realtime_defer.go/middleware — accepted upstream behavior,
  not fork divergence. L1 fixed — ledger section headers now count
  enforced #nosec markers, not grouped sites.

## Block 14 addendum (2026-12-22) — activity graphs + diagnostics (#1435)

- Server: activityGraphWindow (?window=/?timezone=/repeated ?model=) +
  handleAPIActivityOverview/Diagnostics under grant.Operator; routes +
  route-table entries + TestServer_ActivityGraphShortWindows. Store
  contracts and sqlite implementations were already current from the
  store block.
- UI: ui_dist/js/components/activityGraphs.js (vanilla port of upstream's
  Svelte graphs) + api helpers + CSS; mounted on the Activity page.
- Fresh-eyes review #2 (ses_d649ce85effeylzNF7RN8GAqg1): H1 fixed —
  latency p95 overlay rewritten as a ghost bar behind p50 (timelineSVG
  gained cap/ghost overlay modes); M1 barRow label escaped; M2 heatmap
  docs corrected (hourly series only for coarser-than-hour buckets, 1h/
  12h windows skip); L1 loading state immediate + no-op clear() removed;
  L2 graph refreshes skipped while hidden.

## Block 15 addendum (2026-12-22) — capture deletion (#1431)

- DELETE /api/captures/{id} + dialog Delete button + View-button hiding;
  fork convention: {id} is the activity row ID (GET/pin/unpin parity),
  upstream addresses the capture ID string directly.
- Fresh-eyes review #3 (ses_d64907c25ffeklUyb5g8kZJi1h): M1 fixed — the
  captures-disabled branch answers 503 instead of 404 so the UI's
  404-tolerant deleteCapture cannot silently no-op with captures
  disabled (fork divergence, commented in the handler). L1 fixed — the
  dialog snapshots activityID/onDeleted before the await so closing
  mid-delete still hides the View button. L2 fixed — deletedCaptureIds
  clears only after refreshed rows are applied.
- deleteCaptureByID ported verbatim (no request context — repository size
  accounting); CaptureRepository.Delete existed since the store block.
- Test wiring note: the handler reads activity from s.store and the
  capture from s.metrics' captures DB — do NOT swap s.metrics for
  newTestMetricsMonitor (separate store); reuse the default monitor with
  enableCaptures = true.

## Block 16 addendum (2026-12-22) — maxRequestBodyMB + passthrough hangup

- #1249: config maxRequestBodyMB + MaxRequestBodyBytes; contenttype cap
  parameterized; model chain, translated dispatch and tailcat pass it.
- #1424: passthrough.go (serveLocalPassthrough + readPassthroughBody +
  memBody); pause pre-check uses locks (lock.All), not upstream's pause;
  /upstream, /comfyui, /audiocpp dispatch through it; metrics middleware
  marks capture-read bodies memBody.
- Fresh-eyes review #4 (ses_d647a86a2ffeEls1iqAPbvqhFs): H1 fixed —
  FetchContext now preserves the read error under ErrNoModelInContext
  (multi-%w) and CreateRequestContextMiddleware maps *http.MaxBytesError
  to 413, so chunked over-limit bodies answer 413 on the model chain too
  (previously 404); regression test added. M1 — passthrough pause
  pre-check kept as defense-in-depth with a doc comment. L1 changelog
  subtest count fixed; L2 test literals split per field; L3 KB guide
  notes the capture-read interaction.
- Verified already-synced this session: #1506 (UI sessions, block 8) and
  internal/server/usage (0 diff lines vs upstream, incl. Crucible #1515).
- .gitleaksignore: config.example.yaml fingerprint re-lined (333 -> 341).

## Block 17 addendum (2026-12-22) — issue #30: tool & MCP stats

- First fork-native feature after the upstream port completed (block 16).
- User decisions: retention independent of activity (toolStatsMaxRows,
  default 10000, pruned at insert); both called + offered; raw Anthropic
  passthrough extraction deferred to phase 2.
- swaputil.MemBody types restored bodies for safe re-reads; passthrough's
  memBody aliases it.
- Called counts come from responses only (conversation replay would
  multiply request-side counting).
- toolStatsMaxRows also feeds the fleet tab later (#31 follow-up).
- Fresh-eyes review #5 (ses_d6446c325ffe3dmMMk53edRBq1): M1 fixed — offered
  and called now carry independent per-request budgets (a >=64-tool
  definition list no longer erases the response's call records; regression
  test added). M2 fixed — ReadBufferedBody seeks to start before and after
  the read (non-destructive). L1 warnf helper; L2 dead seen param dropped;
  L3 toolSource comment softened (syntactic grouping, not registry
  membership).

## Block 18 addendum (2026-12-22) — issue #31: fleet tab

- GET /api/fleet (operator) + Fleet UI tab; user decisions: reachable
  non-llama-swap peers show as "upstream, no stats"; hardware panels
  fetched for live peers.
- tailcat-transport peers are not probed (needs the tailcat dialer);
  documented in the handler comment and changelog.
- 4s TTL cache; probe timeouts 3s/5s, independent of the peers' 60s
  responseHeader timeout; keys/URLs never serialized.
- Fresh-eyes review #6 (ses_d643c8b60ffe0UanXWPc4cQc66): verdict SHIP.
  M1 fixed — peer response drain bounded to 1MB. M2 fixed — the totals
  card's model chip relabeled "Configured models" to match what it
  counts. L1 — changelog wording notes a failed catalog fetch's error
  text can name the peer's host (same as /api/peers). L2 fixed — fetch
  failure clears the stale sub-line and empty-state. L3 (cold-cache
  stampede) accepted as-is.

## Hotfix addendum 2 (2026-12-22) — Windows CI failure (issue via PR #32 CI)

- Symptom: go-ci-windows `make test-all` exited 2 at head 330b9bf.
- Root cause: TestExtractToolRecords_StreamedCallsAccumulatePerIndex
  asserted records in CallIndex order, but toolCallsFromSSE built them by
  iterating a Go map (random order). It passed -short runs by luck and
  failed in full-suite runs — the CI failure was reproduced locally with
  `go test -count=1 ./internal/...` (exit 1, -> make exit 2).
- Fix: toolCallsFromSSE now emits streamed calls sorted by CallIndex
  (deterministic output); the suite was run 4x consecutively, all green.
- Local env note: -race cannot run in this container (no cgo) — race
  verification on the new concurrent code (fleet) is by inspection; the
  CI run provides it.

## Block 19 addendum (2026-12-22) — fleet page hardware view (user feedback)

- User expectation for #31: VRAM+RAM graph, CPU usage graph, GPU usage
  graph, disk available, and which model is loaded — per peer.
- perf: new disk.total/disk.free system metrics (sysmon reads the
  filesystem the process runs from; gopsutil disk.Usage, "/" resolves to
  the working directory's drive on Windows).
- perf_legacy: sys_stats gain disk_total_mb/disk_free_mb; the fixture
  tests assert the other metrics exactly and the disk readings for
  presence+sanity (real filesystem, machine-specific values).
- fleet: live peers now also forward /api/performance (TRIMMED to the
  last 40 ticks per series — a peer keeps hours of history; the first
  implementation marshaled []gjson.Result structs and silently dropped
  every field, caught by verifying against a real two-instance fleet)
  and /running (flattened to model+state pairs; peer cmd/proxy lines
  deliberately dropped, asserted non-leak).
- ui: fleet cards render CPU/RAM/VRAM/GPU-util sparklines from the
  forwarded series (VRAM+GPU only when the peer has GPUs — CPU+RAM on
  every live peer), a Disk line, and a Loaded: models row with process
  states. Selftest stub extended; runner green (176/176) in Chromium
  against the built binary AND against a real two-instance fleet
  (verified live values: mem 5.8/15.7 GB, disk 379.7/518.1 GB free).

## Hotfix addendum 4 (2026-12-22) — BusyCheckHold flake (Windows CI round 2)

- After hotfixes 1-2, Windows CI still failed:
  TestProcessCommand_BusyCheckHold "must stay busy during the hold".
- Root cause (instrumented with field-level snapshots): Busy() returns
  true while a KICK IS PENDING (kickSeq != probedSeq), so step 1 of the
  test passed before the poller ever observed busy=true. The test then
  flipped running=false; the poller's first probe saw the empty queue,
  busyActive never went true, no hold was armed (busyUntil stayed 0),
  and every hold assertion failed. Fast Linux machines win the
  schedule race; slow -race runners lose it.
- Fix: step 1 waits for busyActiveFlag() && Busy() (the poller OBSERVED
  busy), and the hold assertions were rewritten to observe windows
  (assert.Never !Busy for 1s after the flag clears = inside the 2s
  hold, then Eventually !Busy within 4s) instead of point-in-time
  checks at the hold boundary. Verified: BusyCheckHold x10 and the
  whole process package x3, all green.

## Hotfix addendum 3 (2026-12-22) — two genuine Windows test failures

From the PR #32 Windows CI log (run 50975094547):
1. TestAuth_AuthFileConcurrentReload — os.Rename over auth.yaml failed
   with "Access is denied": Windows denies renaming over a file another
   goroutine holds open (POSIX allows it). writeAuthFile now retries the
   rename for up to 20x25ms on windows.
2. TestConfig_LoadWindows — expected peerModels nil, actual initialized:
   the windows twin of TestConfig_LoadPosix was missing the derived-state
   reset (config.peerModels = nil) that the posix test has (LoadConfig
   initializes the index since block 11).
Both are Linux-invisible (windows-tagged files never compile here);
GOOS=windows go vet now type-checks them and passes. Full non-short
suite green locally after the previous flaky-test fix.

## CI addendum (2026-12-22) — UI selftests via Playwright

- .github/workflows/ui-selftest.yml + scripts/ci/ui-selftest.py +
  make ui-selftest.
- Key insight: __selftest.html imports its own modules and never loads
  main.js — against a deliberately broken build it passed 175/175 while
  the UI was blank. The runner's app-mount phase (#app mounted, no
  console errors, no 4xx subresources) is the blank-page detector.
- Both paths proven locally: PASS (175/175, exit 0) on the fixed build,
  FAIL (exit 1) on a broken rebuild.

## Hotfix addendum (2026-12-22) — blank web UI

- js/signinGate.js imported ../uiAuth.js (404); fixed to ./uiAuth.js.
- New TestServer_UIModuleImportsResolve walks the embed FS (rooted at
  ui_dist) and fails on any unresolvable relative import; proven both
  ways (broken import FAILs, fix PASSes).
- Browser verification with Playwright + headless Chromium against the
  built binary: app mounts, 10 tabs render, 175/175 __selftest.html
  checks green, zero console errors. Container needed libatomic1 and the
  chromium GPU/driver libs installed to run headless chromium.

## Block 12 addendum (2026-12-21/22) — inference locking + pause/resume

- internal/lock ported verbatim (#1521): persistent pause-all/per-model
  locks in the store's key-value table; Locks nil-receiver safe for
  hand-built test servers.
- base router: SetStartGate + start-gate check before doSwap; gate refusal
  reports SwapDone{Err} so waiters fail instead of hanging.
- server: pause.go (handleAPIPause/Resume, lock-then-unload), routes
  POST /api/models/pause[/model], /resume[/model], SSE pauseChanged push
  (snapshotMu ordering like upstream), locks.Check gates local dispatch +
  /upstream + comfyui + audiocpp passthroughs (after grant), preload and
  restore skip locked models.
- swaputil: ErrInferencePaused/ErrModelPaused/ErrLocksUnreadable +
  InferencePausedEvent (0x0B).
- Fresh-eyes fixes: locks.Check moved after grant check in dispatch
  (upstream order: grant first); stubRouter.Unload invokes onUnload;
  dispatch grant check for /upstream passthrough; snapshotMu declaration
  moved above all closures; gosec ledger G104 ×17.

## Block 9 addendum (2026-12-21) — perf monitors hard session

- internal/perf + perf/monitor ported verbatim from upstream #1382 (Controller
  with pluggable monitors, config performance.monitors schema, per-tool
  monitors incl. fork-origin sysfs_linux.go); server consumers rewired
  (Prometheus /metrics from Snapshot; /api/performance legacy adapter
  translating metric history into sys_stats/gpu_stats so the vanilla UI is
  unchanged); cmd/monitor-test removed with the old API.
- gosec: new upstream monitors' findings ledgered per-line (G115/G204/G304/
  G104/G703); ledger rebalanced after old perf markers retired.
## Block 11 addendum (2026-12-21) — peer model catalogs

- internal/config peer_models.go + peer.go replaced with upstream's catalog
  architecture (atomic shared peer model index, discovery rules, namespace
  validation over literal+discovered models); load.go initializes
  config.peerModels after building it; config.go gains DiscoveryPeerFor in
  ResolveBaseModel so selectors/pins may name discovery models.
- internal/router peer.go replaced (byID routing, FQN+bare names) and
  peer_catalog.go added (fetch loops, status, store persistence, manual
  refresh coalescing); PeerRouter interface added to router.go; server
  StartCatalog wiring + /api/peers endpoints + PeerCatalogChangedEvent
  (swaputil 0x0D); /v1/models renders catalog records via peerCatalogRecord
  (fork-simplified: no reasoning-shape normalization, modelRecord predates).
- helpers_test.go gains peerRoutes/testPeerRoute; stubRouter gains
  CatalogStatus/RefreshCatalog; peerStub adapter wraps Router for
  newTestServerWithConfig.
- Gates green: 31 pkgs short tests, vet, gosec ×3, semgrep clean, gitleaks
  working-tree clean.
