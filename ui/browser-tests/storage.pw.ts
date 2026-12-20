import { expect, test } from "@playwright/test";
import { mkdirSync } from "node:fs";
import { resolve } from "node:path";

test("storage leftovers can be selected, cancelled, and deleted", async ({ page }) => {
  const unusedPath = "/models/unused/model-Q4.gguf";
  const duplicatePath = "/models/owner/duplicate.gguf";
  const firstShard = "/models/owner/large-00001-of-00002.gguf";
  const secondShard = "/models/owner/large-00002-of-00002.gguf";
  const group = "/models/owner/large.gguf";
  const makeItem = (path: string, identity: string, extra: Record<string, unknown> = {}) => ({
    kind: "incomplete_model",
    path,
    size: 1024,
    modifiedAt: "2026-12-20T12:00:00Z",
    identity,
    ...extra,
  });
  const normalItems = [
    makeItem(duplicatePath, "dev:1:ino:20:size:1024:mtime:1", { kind: "duplicate", duplicateOf: "/models/owner/primary.gguf" }),
    makeItem(firstShard, "dev:1:ino:21:size:1024:mtime:1", { kind: "unused_model", group }),
    makeItem(secondShard, "dev:1:ino:22:size:1024:mtime:1", { kind: "unused_model", group }),
    makeItem(unusedPath, "dev:1:ino:23:size:1024:mtime:1", { kind: "unused_model", role: "model" }),
  ];
  let duplicateScanFinished = false;
  let deleteRequest: { identities: string[] } | undefined;
  const completedScan = {
    id: "scan-1", title: "Find exact duplicate model files", kind: "storage-scan", state: "done",
    bytesDone: 10, bytesTotal: 10, bytesPerSec: 0, message: "", result: { duplicates: [] },
  };
  const storageTask = {
    id: "delete-1", title: "Delete selected storage leftovers", kind: "delete", state: "done",
    bytesDone: 4, bytesTotal: 4, bytesPerSec: 0, message: "",
    result: { entries: [
      { identity: "dev:1:ino:20:size:1024:mtime:1", path: duplicatePath, status: "deleted" },
      { identity: "dev:1:ino:21:size:1024:mtime:1", path: firstShard, status: "skipped", code: "changed" },
      { identity: "dev:1:ino:22:size:1024:mtime:1", path: secondShard, status: "deleted" },
      { identity: "dev:1:ino:23:size:1024:mtime:1", path: unusedPath, status: "deleted" },
    ] },
  };
  await page.addInitScript(() => sessionStorage.setItem("/api/manager/key", "browser-test-key"));
  await page.route("**/api/manager/settings", (route) => route.fulfill({ json: {
    configSha: "config-1",
    settings: { dirs: [{ id: "models", label: "Models", path: "/models" }], vramGiB: 16, ramGiB: 32, freeMarginPercent: 5, downloadLimitMBps: 0, allowedFlags: [], templates: {} },
    groups: [], mounts: [],
  } }));
  await page.route("**/api/manager/routing?*", (route) => route.fulfill({ json: {
    configSha: "config-1", use: "group", pools: null, proposedPools: { vram: 16384, ram: 0 }, models: [], groups: {}, globalTTL: 600,
  } }));
  await page.route("**/api/manager/storage", (route) => route.fulfill({ json: { devices: [{
    identity: "dev:1", paths: ["/models"], totalBytes: 10000, freeBytes: 4000, inUseBytes: 2000,
    unconfiguredBytes: 1000, leftoverBytes: 1500, otherBytes: 1500,
  }] } }));
  await page.route("**/api/manager/storage/leftovers", (route) => route.fulfill({ json: { items: normalItems } }));
  await page.route("**/api/manager/storage/duplicates", async (route) => {
    duplicateScanFinished = true;
    await route.fulfill({ json: completedScan });
  });
  await page.route("**/api/manager/storage/delete", async (route) => {
    deleteRequest = route.request().postDataJSON();
    await route.fulfill({ json: storageTask });
  });
  await page.route("**/api/manager/tasks", (route) => route.fulfill({ json: [] }));

  await page.goto("/browser-tests/storage.html");
  await expect(page.getByRole("heading", { name: "Storage" })).toBeVisible();
  await expect(page.getByText("/models", { exact: true }).first()).toBeVisible();
  await page.getByRole("button", { name: "Find duplicates" }).click();
  await expect(page.getByText("Duplicate scan: done")).toBeVisible();
  expect(duplicateScanFinished).toBe(true);

  const selectUnused = page.getByRole("checkbox", { name: "Select unused model model-Q4.gguf" });
  const selectShardModel = page.getByRole("checkbox", { name: "Select unused model large.gguf" });
  await expect(selectUnused).not.toBeChecked();
  await page.getByRole("button", { name: "Select all leftovers" }).click();
  await expect(selectUnused).not.toBeChecked();
  await selectShardModel.check();
  await selectUnused.check();
  await page.getByRole("button", { name: "Delete selected" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText(/This cannot be undone/)).toBeVisible();
  await expect(dialog.getByText(/3 items, 4 files, totaling 4 KiB/)).toBeVisible();
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await expect(dialog).toBeHidden();
  await expect(selectUnused).toBeChecked();

  await page.getByRole("button", { name: "Delete selected" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  const screenshots = resolve(process.cwd(), "../../handoff");
  mkdirSync(screenshots, { recursive: true });
  await page.screenshot({ path: resolve(screenshots, "p6-desktop.png"), fullPage: true });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.screenshot({ path: resolve(screenshots, "p6-mobile.png"), fullPage: true });
  await page.getByRole("dialog").getByRole("button", { name: "Delete files" }).click();
  await expect(page.getByText("3 files removed.")).toBeVisible();
  await expect(page.getByText(/large-00001-of-00002\.gguf.*file changed after the list was loaded/i)).toBeVisible();
  expect(deleteRequest?.identities).toHaveLength(4);
});
