import { expect, test, type Locator } from "@playwright/test";

test.use({ reducedMotion: "reduce" });

// Heights in px of each series' bar in the chart's last bucket, in series order.
async function barHeights(chart: Locator) {
  return chart.locator(".timeline-bucket").first().locator(".timeline-bar")
    .evaluateAll((bars) => bars.map((bar) => bar.getBoundingClientRect().height));
}

test("hiding a large stacked series rescales the chart so a small one is visible", async ({ page }) => {
  await page.goto("/browser-tests/activity-timeline.html");
  const chart = page.locator("#stacked");
  const cached = chart.getByRole("button", { name: "Cached input", exact: true });
  const output = chart.getByRole("button", { name: "Output", exact: true });

  await expect(cached).toHaveAttribute("aria-pressed", "true");
  const [, , outputBefore] = await barHeights(chart);
  expect(outputBefore).toBeLessThan(2);

  await cached.click();
  await expect(cached).toHaveAttribute("aria-pressed", "false");
  const [uncached, cachedBar, outputAfter] = await barHeights(chart);
  expect(cachedBar).toBe(0);
  expect(outputAfter).toBeGreaterThan(10);
  expect(uncached).toBeGreaterThan(outputAfter);
  await expect(chart.getByRole("slider")).toHaveAttribute("aria-valuetext", /Uncached input: 8,000 Output: 600$/);

  await cached.click();
  await expect(cached).toHaveAttribute("aria-pressed", "true");
  expect((await barHeights(chart))[2]).toBeCloseTo(outputBefore);

  await output.press("Space");
  await expect(output).toHaveAttribute("aria-pressed", "false");
  expect((await barHeights(chart))[2]).toBe(0);
});

test("the last visible series cannot be hidden", async ({ page }) => {
  await page.goto("/browser-tests/activity-timeline.html");
  const chart = page.locator("#stacked");

  await chart.getByRole("button", { name: "Uncached input", exact: true }).click();
  await chart.getByRole("button", { name: "Cached input", exact: true }).click();
  await expect(chart.getByRole("button", { name: "Output", exact: true })).toBeDisabled();
  expect((await barHeights(chart))[2]).toBeGreaterThan(0);
});

test("trend timelines keep a static legend", async ({ page }) => {
  await page.goto("/browser-tests/activity-timeline.html");
  const chart = page.locator("#trend");

  await expect(chart.getByText("p95")).toBeVisible();
  await expect(chart.getByRole("button")).toHaveCount(0);
});
