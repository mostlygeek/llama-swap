import { expect, test } from "@playwright/test";
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";

const placement = { gpus: [
  { uuid: "GPU-11111111-1111-1111-1111-111111111111", capacityMiB: 24000, marginMiB: 1000, externalMiB: 500 },
  { uuid: "GPU-22222222-2222-2222-2222-222222222222", capacityMiB: 24000, marginMiB: 1000, externalMiB: 500 },
] };

test("two-GPU settings show per-card budgets and Automatic Fulcro placement", async ({ page }) => {
  await page.addInitScript(() => sessionStorage.setItem("/api/manager/key", "secret"));
  await page.route("**/api/manager/settings", (route) => route.fulfill({ json: {
    configSha: "cfg",
    settings: { dirs: [], vramGiB: 0, ramGiB: 0, freeMarginPercent: 0, allowedFlags: [], templates: {
      p40: { cmd: "llama-server ${PORT}", group: "large", ttl: 600, defaultCtx: 8192, maxCtx: 262144, kvTypes: ["q8_0"] },
    } },
    detected: { vramGiB: 24, ramGiB: 16, ramUsedGiB: 10, ramCacheGiB: 3, gpu: "Tesla P40", gpus: [
      { index: 0, uuid: placement.gpus[0].uuid, name: "Tesla P40", vramMiB: 24576 },
      { index: 1, uuid: placement.gpus[1].uuid, name: "Tesla P40", vramMiB: 24576 },
    ] }, groups: ["large"], mounts: [], startup: undefined,
  } }));
  await page.route("**/api/manager/routing?**", (route) => route.fulfill({ json: {
    configSha: "cfg", use: "capacity", pools: {}, proposedPools: { vram: 24576, ram: 16384 }, globalTTL: 600,
    placement, detectedGPUs: [
      { index: 0, uuid: placement.gpus[0].uuid, name: "Tesla P40", vramMiB: 24576 },
      { index: 1, uuid: placement.gpus[1].uuid, name: "Tesla P40", vramMiB: 24576 },
    ], running: ["qwen"], placementRuntime: { gpus: [{ uuid: placement.gpus[0].uuid, usedBytes: 7000 * 1048576 }, { uuid: placement.gpus[1].uuid, usedBytes: 0 }], instances: [{ model: "qwen", gpus: [placement.gpus[0].uuid], state: "ready", role: "primary" }] }, groups: { large: { swap: true, exclusive: true, persistent: false, members: ["qwen"] } },
    models: [{ id: "qwen", group: "large", vramMiB: 7000, ramMiB: 1000, cpuMiB: 0, current: null, ttl: 600, ctx: 32768, kvType: "q8_0", estimated: true, placementSingleMiB: 8000 }],
  } }));
  await page.goto("/browser-tests/settings-placement.html");
  const placementView = page.getByRole("region", { name: "Automatic Fulcro GPU placement" });
  await expect(placementView.getByText("GPU0 · Tesla P40")).toBeVisible();
  await expect(placementView.getByText("GPU1 · Tesla P40")).toBeVisible();
  await expect(page.getByText("Total: 48.0 GiB")).toBeVisible();
  await expect(page.getByText(/complete model must fit on one card/)).toBeVisible();
  await expect(page.getByRole("heading", { name: "Automatic (Fulcro)" })).toBeVisible();
  await expect(page.getByRole("columnheader", { name: "Group" })).toHaveCount(0);
  await expect(page.getByText("8,000 MiB")).toBeVisible();
  await expect(placementView.getByText("Loaded models: qwen")).toBeVisible();
  await expect(placementView.getByText("Measured use: 7,000 MiB")).toBeVisible();
  await expect(page.getByText(/A 0% free-space margin/)).toBeVisible();
  const captureDir = fileURLToPath(new URL("../../handoff/capturas/", import.meta.url));
  await mkdir(captureDir, { recursive: true });
  await page.screenshot({ path: new URL("../../handoff/capturas/settings-two-gpu.png", import.meta.url).pathname, fullPage: true });
});
