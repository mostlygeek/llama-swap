import { expect, test } from "@playwright/test";

test("GPU sets expand to show each card, load state, and capacity warning", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/browser-tests/gpu-set.html");
  const summary = page.getByText("q35", { exact: true }).first();
  await expect(summary).toBeVisible();
  await page.getByText("2 GPU copies").click();
  await expect(page.getByText("q35-g0")).toBeVisible();
  await expect(page.getByText("GPU 0 · Tesla P40")).toBeVisible();
  await expect(page.getByText("q35-g1")).toBeVisible();
  await expect(page.getByText("Loaded", { exact: true })).toBeVisible();
  await expect(page.getByText("Reserved pool capacity exceeds detected GPU VRAM")).toBeVisible();
  await page.screenshot({ path: test.info().outputPath("gpu-set.png"), fullPage: true });
});


test("GPU conversion previews a diff before applying its fingerprint", async ({ page }) => {
  const stages: string[] = [];
  await page.route("**/api/manager/gpu-set/convert", async (route) => {
    const request = route.request().postDataJSON();
    stages.push(request.stage);
    if (request.stage === "preview") await route.fulfill({ json: { diff: "--- current\n+++ proposed\n-model q35\n+selector q35", configSha: "cfg", planSha: "plan" } });
    else await route.fulfill({ status: 202, json: { id: "task-1", state: "queued" } });
  });
  await page.goto("/browser-tests/gpu-set.html?fixed");
  await page.getByRole("button", { name: "Convert to all GPUs" }).click();
  await page.getByRole("button", { name: "Review conversion" }).click();
  await expect(page.getByText("Configuration diff")).toBeVisible();
  await expect(page.getByText("+selector q35")).toBeVisible();
  await page.screenshot({ path: test.info().outputPath("gpu-convert-preview.png"), fullPage: true });
  await page.getByRole("button", { name: "Apply conversion" }).click();
  await expect.poll(() => stages).toEqual(["preview", "apply"]);
});
