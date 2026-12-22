# 2026-12-22 — Activity page: `deletedCaptureIds is not defined`

## Symptom

The `/activity` page logged on every refresh, with the table staying
empty/stale:

```
activityTable.js:454 Failed to refresh activity:
  ReferenceError: deletedCaptureIds is not defined
    at cellHtml (activityTable.js:114:7)
    at renderBody (activityTable.js:334:29)
    at refresh (activityTable.js:450:7)
```

Same console also showed `table-sort.js:113` TypeErrors and
`contentscript.js` MetaMask warnings — neither is this repo's code
(`table-sort.js` has never existed here; verified with
`git log --all --diff-filter=A -- '*table-sort.js'` and `git log -S`).

## Diagnosis

`cellHtml` is a module-level helper in
`internal/server/ui_dist/js/components/activityTable.js`, but its
Capture branch reads `deletedCaptureIds.has(m.id)` while the Set is a
`const` declared inside `ActivityTable()` (per-instance state, comment
references #1431). Module code cannot see it → every row render throws
→ `refresh()`'s try/catch logs and gives up.

The `ui-selftest` suite never caught it: it had no ActivityTable tests,
and a live selftest server with zero activity rows takes the
`rows.length === 0` early return in `renderBody()`, never reaching
`cellHtml`. `make go test` only covers serving/embedding of the UI.

## Change

```diff
--- internal/server/ui_dist/js/components/activityTable.js
-function cellHtml(m, key, loadingCaptureId, pinningId) {
+function cellHtml(m, key, loadingCaptureId, pinningId, deletedCaptureIds) {
...
-    bodyEl.innerHTML = rows.map((m) => `<tr class="activity-tr">${cols.map((c) => cellHtml(m, c.key, loadingCaptureId, pinningId)).join("")}</tr>`).join("");
+    bodyEl.innerHTML = rows
+      .map(
+        (m) =>
+          `<tr class="activity-tr">${cols.map((c) => cellHtml(m, c.key, loadingCaptureId, pinningId, deletedCaptureIds)).join("")}</tr>`
+      )
+      .join("");
```

Same pattern as the existing `loadingCaptureId`/`pinningId` parameters.
Chose parameter passing over hoisting the Set to module scope to keep
the state per-instance (two mounted tables must not share transient
UI state).

Regression tests in `internal/server/ui_dist/__selftest.html`:

- group "activity table — row rendering": mock
  `GET /api/metrics/activity` with two rows (capture present vs
  absent), mount `ActivityTable({ storagePrefix: "selftest-activity"
  })`, assert row count/ids/model links/capture buttons/speed
  formatting/pagination totals.
- group "activity table — deleted capture badge": full flow — click
  View (mocks `GET /api/captures/42`), Delete in the dialog
  (`window.confirm` stubbed, `DELETE /api/captures/42` → 200), assert
  the transient "deleted" badge, then `table.refresh()` restores the
  View button.

Confirmed the row-rendering test fails on the unfixed code (`expected
0 === 2` — no rows render) and passes with the fix.

## Commands

    go build -o build/llama-swap .
    python3 scripts/ci/ui-selftest.py --url http://127.0.0.1:8081  # 179/179 green
    aidc-scan                                                      # semgrep+gitleaks clean

## Verification

- 179/179 selftests green with the fix (was 176 before; +3 new).
- With the fix reverted, the row-rendering test fails — real
  regression cover.
- No Go code changed; `make gosec`/`go test` untouched paths.
- `aidc-scan`: clean.

## Notes

- First ActivityTable coverage in the selftest suite; the deleted-badge
  group covers the onDeleted → "deleted" → refresh-clears flow that was
  previously only manual.
- `deletedCaptureIds` still clears on every refresh, so a deleted
  capture shows "deleted" only until the next fetch — unchanged
  behavior, it just works now.
