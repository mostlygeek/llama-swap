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
  await expect(page.getByText("Estimated copy exceeds GPU capacity")).toBeVisible();
  await page.screenshot({ path: test.info().outputPath("gpu-set.png"), fullPage: true });
});
