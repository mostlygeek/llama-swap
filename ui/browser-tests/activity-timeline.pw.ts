import { expect, test } from "@playwright/test";

test("cache hit rate line bridges empty buckets", async ({ page }) => {
  await page.goto("/browser-tests/activity-timeline.html");
  const line = page.locator("#gap svg path[stroke-width='2']");
  // 80% in the first bucket joins 40% in the last, skipping the empty middle.
  await expect(line).toHaveAttribute("d", /^M[\d.]+,20L[\d.]+,60$/);
  await expect(page.locator("#gap svg path[d$='h0.01']")).toHaveCount(0);
});

test("a single cache hit rate point is drawn as a dot", async ({ page }) => {
  await page.goto("/browser-tests/activity-timeline.html");
  await expect(page.locator("#single svg path[stroke-width='2']")).toHaveAttribute("d", /^M500,50$/);
  await expect(page.locator("#single svg path[d='M500,50 h0.01']")).toHaveCount(1);
});
