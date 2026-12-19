import { expect, test } from "@playwright/test";

test("in-flight table displays GPU placement and resolved selector at mobile width", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/browser-tests/inflight-requests.html");
  const showRequests = page.getByTitle("Show in-flight requests");
  if (await showRequests.count()) await showRequests.click();

  const headers = await page.getByRole("columnheader").allTextContents();
  expect(headers.indexOf("GPU")).toBe(headers.indexOf("Model") + 1);

  const selectorRow = page.getByRole("row").filter({ hasText: "q35 → q35-g1" });
  await expect(selectorRow).toBeVisible();
  const selectorCells = selectorRow.getByRole("cell");
  await expect(selectorCells.nth(2)).toContainText("q35 → q35-g1");
  await expect(selectorCells.nth(3)).toHaveText("0");
  await expect(selectorCells.nth(3).locator("span")).toHaveAttribute("title", "Tesla P40 · GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa");

  const splitRow = page.getByRole("row").filter({ hasText: "split" });
  await expect(splitRow.getByRole("cell").nth(3)).toHaveText("0 + 1");
  await expect(page.getByRole("row").filter({ hasText: "queued" }).getByRole("cell").nth(3)).toHaveText("—");
  await expect(page.getByRole("row").filter({ hasText: "peer" }).getByRole("cell").nth(3)).toHaveText("—");
  await page.screenshot({ path: test.info().outputPath("inflight-requests.png"), fullPage: true });
});
