# 2026-12-22 — Fleet GPU TEMP graph + gpu_stats time-series fix

## Symptom

Request: the first hardware graph on /fleet peer cards should be GPU
temperature. First implementation (frontend-only, folding `temp_c`
from `performance.gpu_stats`) would never have rendered against a real
backend — the fresh-eyes review disproved the premise that `gpu_stats`
is per GPU per tick.

## Diagnosis

`seriesToLegacySnapshots` (internal/server/perf_legacy.go) keyed GPU
snapshots by device ID and overwrote one struct per tick:

```go
g, ok := gpus[dev.ID]   // one struct per GPU, Timestamp overwritten
```

so the payload held one snapshot per GPU (latest values, shared
timestamp) while `sys_stats` was a genuine per-tick series. Frontend
consumers render `gpu_stats` as a time series: the fleet VRAM/GPU
sparklines were silently suppressed by `values.length < 2` (pre-
existing — they never rendered against a real backend), and the
Performance page's GPU charts had a single point per GPU. The
reviewer verified by executing the serializer on 2 GPUs × 2 ticks:
2 gpu_stats entries, both at the last tick's timestamp.

Secondary: unreported temps serialize as `"temp_c": 0`
(`TempC int`, no omitempty), so a `!= null` guard never fires; the
codebase's sentinel is `> 0` (performance.js `vram_temp_c > 0`).

## Change

- perf_legacy.go: GPU snapshots keyed by (device ID, tick); emitted in
  time order, stable device order within a tick; doc comment updated.
- perf_legacy_test.go: `TestSeriesToLegacySnapshots_GPUTimeSeries` —
  2 GPUs × 2 ticks → 4 snapshots, ordering + values (fails on the old
  overwrite: Len 2 ≠ 4).
- fleet.js: `perfSeries` folds `temp_c > 0` per tick (avg over
  reporters); GPU TEMP `sparkCard` first with `fleet-spark--wide`
  (grid-column: span 2) → temp row 1, CPU+RAM row 2, VRAM+GPU row 3 —
  the fixed 2-col grid stays even; peers without temp keep 2×2.
- newpages.css: `.fleet-spark--wide { grid-column: span 2 }`.
- __selftest.html: fleet mock is 2 GPUs × 2 ticks with one
  `temp_c: 0`; assertions pin TEMP-first order, the average
  ((62+70)/2 → "66°C"), unreported exclusion, and GPU util average
  ("55%").

## Commands

    gofmt -w internal/server/perf_legacy*.go
    go test -v -run TestSeriesToLegacySnapshots ./internal/server/   # 3 passed
    go test -short ./internal/server/ ./internal/perf/               # 678 passed
    go vet ./internal/server/                                        # clean
    python3 scripts/ci/ui-selftest.py --url http://127.0.0.1:8081    # 180/180
    aidc-scan                                                        # clean

## Verification

Selftests 180/180; screenshots (playwright, route-mocked data) show
GPU TEMP leading full-width with current reading on both live peers;
`go vet` clean (staticcheck not installed in this container — `make
test-dev`'s staticcheck step could not run).

## Notes

- Backend + frontend changed together: the serializer now matches the
  shape the UIs always assumed; no frontend fallback for the old shape
  was added (peers must run this build for GPU history — older peers
  degrade to no VRAM/GPU/TEMP sparks, as before).
- This fix also un-breaks the Performance page's GPU time-series
  charts, which read the same endpoint.
