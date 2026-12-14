import { expect, test } from "@playwright/test";

test("token throughput plots prefill and decode separately", async ({ page }) => {
  await page.goto("/browser-tests/activity-graphs.html");
  const chart = page.locator('[data-slot="card"]').filter({ has: page.getByRole("heading", { name: "Token usage" }) });

  await chart.getByRole("button", { name: "Tokens/sec" }).click();
  const throughput = chart.getByRole("slider", { name: "Token throughput by time" });
  // The largest individual rate is 600 t/s. Stacking it with 80 t/s rounds the axis up to 800 t/s.
  await expect(chart.getByText("600 t/s", { exact: true })).toBeVisible();
  await expect(chart.getByText("800 t/s", { exact: true })).toHaveCount(0);
  await expect(chart.locator("svg path[stroke-width='1.75'][style*='opacity: 1']")).toHaveCount(2);
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: 600 t\/s Output: 80 t\/s Cached input: 50 tokens/);
  await throughput.press("End");
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: No data Output: No data/);

  await chart.getByRole("button", { name: "Totals" }).click();
  await expect(chart.locator("svg")).toHaveCount(0);
  const totals = chart.getByRole("slider", { name: "Token usage by time" });
  await totals.press("Home");
  await expect(totals).toHaveAttribute("aria-valuetext", /Uncached input: 150 Cached input: 50 Output: 60/);
});
