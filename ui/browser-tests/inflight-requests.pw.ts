import { expect, test } from "@playwright/test";

const first = "GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
const second = "GPU-bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb";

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
  await expect(selectorCells.nth(3)).toHaveText("GPU0");
  await expect(selectorCells.nth(3).locator("span")).toHaveAttribute("title", "Tesla P40 · GPU-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa");

  const splitRow = page.getByRole("row").filter({ hasText: "split" });
  await expect(splitRow.getByRole("cell").nth(3)).toHaveText("GPU0 + GPU1");
  await expect(page.getByRole("row").filter({ hasText: "queued" }).getByRole("cell").nth(3)).toHaveText("—");
  await expect(page.getByRole("row").filter({ hasText: "peer" }).getByRole("cell").nth(3)).toHaveText("—");
  await page.screenshot({ path: test.info().outputPath("inflight-requests.png"), fullPage: true });
});

test("activity table shows captured GPU assignment beside Model", async ({ page }) => {
  await page.goto("/browser-tests/inflight-requests.html");
  const table = page.locator("table").last();
  const headers = (await table.getByRole("columnheader").allTextContents()).map((value) => value.trim());
  expect(headers.indexOf("GPU")).toBe(headers.indexOf("Model") + 1);
  const row = table.getByRole("row").filter({ hasText: "q35" });
  await expect(row.getByRole("cell").nth(headers.indexOf("GPU"))).toHaveText("GPU0 + GPU1");
  await expect(row.getByRole("cell").nth(headers.indexOf("GPU")).locator("span").first()).toHaveAttribute("title", `Tesla P40 · ${first}; Tesla P40 · ${second}`);
  await page.getByTitle("Select columns").click();
  await page.getByRole("menuitemcheckbox", { name: "GPU" }).click();
  await expect(table.getByRole("columnheader", { name: "GPU" })).toHaveCount(0);
});
