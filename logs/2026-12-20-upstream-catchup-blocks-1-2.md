# 2026-12-20 — Upstream catch-up session: 232-commit survey, blocks 1–2 landed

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
