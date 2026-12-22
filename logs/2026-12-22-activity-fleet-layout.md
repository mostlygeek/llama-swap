# 2026-12-22 — /activity + /fleet layout fixes, inert window switcher

## Symptom

- /activity: chart text broken — y-tick labels clipped at the SVG edge
  ("1.7k" → "1 7"), bottom-left corner a 3-way overlap ("0" y-tick +
  "from" time + first bucket label), weekday×hour heatmap ~2x scale
  with day names ("Sun".."Sat") clipped to "un/on/ue/ed".
- Clicking the 1H–12H–24H–7D–30D window buttons did nothing.
- /fleet: CPU/RAM/VRAM/GPU spark cards wrapped unevenly at some card
  widths (3+1, orphan GPU card); peers without hardware graphs
  stretched to match the tall live-peer cards (huge blank boxes).

## Diagnosis

- `timelineSVG`/`heatmapSVG` reused `.hist-label` (26px in viewBox
  units — sized for the 1200-wide token histograms rendering at
  ~0.55x). Timeline (~1.14x at 1440px): ticks end-anchored at
  `PAD.left-9=35` overflowed for ≥4-char labels. Heatmap (666-unit
  viewBox): 1384/676 ≈ 2.05x scale at 1440px.
- Corner collision: "0" tick (y=146), `from` (y=156, x=44 start) and
  the i=0 bucket label (centered ≈x=51) all intersected.
- Window switcher: `window_.update(w.id)` passes a string into
  `update(fn)` → `"30d"("7d")` throws TypeError inside the click
  handler → no refetch, no re-render. Found while verifying the label
  fix on 30d: the browser never issued the second request. Sweep of
  `.update(` across ui_dist found this one misuse; all other callers
  pass functions (rest are Chart.js `chart.update` or array proxies).
- Fleet: `repeat(auto-fit, minmax(11rem, 1fr))` wraps per card width
  (1/2/3 cols → 3+1 orphan at ~40rem cards); `.fleet-grid` default
  `align-items: stretch` inflates graph-less peers.

## Change

- `activityGraphs.js`: new `ag-tick` label class (16px) on all
  timeline/heatmap text; `PAD` 44→64 left, 18→26 bottom; bucket labels
  skip i=0 and skip labels within reach of the "to" corner (n=30 daily
  buckets labels i=n-2, center 1135 vs corner 1143 — dropped);
  heatmap gutter 34→44 + `ag-svg-heat` (max-width 40rem → ~0.95x);
  window buttons `window_.set(w.id)`.
- `app.css`: `.ag-tick { font-size: 16px }`,
  `.ag-svg-heat { max-width: 40rem }`.
- `newpages.css`: `.fleet-sparks` → `repeat(2, minmax(0, 1fr))` (fixed
  2×2, `min-width: 0`), `.fleet-grid { align-items: start }`.
- `__selftest.html`: new "activity graphs — window switcher" group —
  mocks overview/diagnostics, clicks through to 30D, asserts the
  `window=30d` fetch and active class.

## Commands

    go build -o build/llama-swap .
    python3 scripts/ci/ui-selftest.py --url http://127.0.0.1:8081  # 180/180 green
    python3 /tmp/opencode/shoot.py 1440,900,2600                   # screenshots
    aidc-scan                                                      # clean

## Verification

- Switcher test fails on `update()` (179/180) and passes with `set()`
  (180/180) — real regression cover.
- 30d window DOM-dumped label positions: last tick x=985, "to" corner
  at x=1192 — no overlap; y-ticks fully inside the viewBox.
- Screenshots at 1440/900/2600 (route-mocked data): charts clean,
  heatmap ~1x with complete day names, fleet 2×2 aligned across peers,
  graph-less peers at natural height.

## Notes

- The window-switcher bug predates this session; the user-visible
  symptom was "nothing happens" on click (console TypeError only).
- Playwright harness lives in /tmp/opencode (shoot.py, crops.py,
  verify30d.py) — route-mocks the API so no repo files are touched;
  reusable for future layout checks.
