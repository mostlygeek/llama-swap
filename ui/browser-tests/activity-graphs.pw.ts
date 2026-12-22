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
  // Cache hit rate is a line on its own 0-100% axis over the stacked bars.
  await expect(chart.locator("svg")).toHaveCount(1);
  await expect(chart.getByText("100%", { exact: true })).toBeVisible();
  const totals = chart.getByRole("slider", { name: "Token usage by time" });
  await totals.press("Home");
  await expect(totals).toHaveAttribute("aria-valuetext", /Uncached input: 150 Output: 60 Cache hit rate: 25% Cached input: 50 tokens/);
});

test("token usage legend toggles metrics on and off", async ({ page }) => {
  await page.goto("/browser-tests/activity-graphs.html");
  const chart = page.locator('[data-slot="card"]').filter({ has: page.getByRole("heading", { name: "Token usage" }) });
  const totals = chart.getByRole("slider", { name: "Token usage by time" });
  const uncached = chart.getByRole("button", { name: "Uncached input", exact: true });
  const output = chart.getByRole("button", { name: "Output", exact: true });
  const cacheRate = chart.getByRole("button", { name: /Cache hit rate/ });

  // Uncached 150 + output 60 stack to 210, so the axis tops out at 240.
  await expect(chart.getByText("240", { exact: true })).toBeVisible();
  await output.click();
  await expect(output).toHaveAttribute("aria-pressed", "false");
  await expect(chart.getByText("160", { exact: true })).toBeVisible();
  await expect(totals).toHaveAttribute("aria-valuetext", /Uncached input: 150 Cache hit rate: 25% Cached/);

  await cacheRate.click();
  await expect(totals).toHaveAttribute("aria-valuetext", /Uncached input: 150 Cached/);
  await expect(chart.getByText("100%", { exact: true })).toBeHidden();
  await expect(uncached).toBeDisabled();

  await output.click();
  await expect(uncached).toBeEnabled();
  await expect(chart.getByText("240", { exact: true })).toBeVisible();

  await chart.getByRole("button", { name: "Tokens/sec" }).click();
  const throughput = chart.getByRole("slider", { name: "Token throughput by time" });
  await expect(uncached).toBeEnabled();
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: 600 t\/s Output: 80 t\/s Cached input: 50 tokens/);

  await output.click();
  await expect(output).toHaveAttribute("aria-pressed", "false");
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: 600 t\/s Cached input: 50 tokens/);
  await expect(chart.getByText("600 t/s", { exact: true })).toBeVisible();
  await expect(chart.locator("svg path[stroke-width='1.75'][style*='opacity: 1']")).toHaveCount(1);
  await expect(uncached).toBeDisabled();

  await output.click();
  await expect(output).toHaveAttribute("aria-pressed", "true");
  await expect(uncached).toBeEnabled();
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: 600 t\/s Output: 80 t\/s Cached input: 50 tokens/);

  // Hiding the dominant line rescales the axis to the visible one.
  await uncached.click();
  await expect(uncached).toHaveAttribute("aria-pressed", "false");
  await expect(chart.getByText("80 t/s", { exact: true })).toBeVisible();
  await expect(chart.getByText("600 t/s", { exact: true })).toHaveCount(0);
  await expect(throughput).toHaveAttribute("aria-valuetext", /Output: 80 t\/s Cached input: 50 tokens/);
  await expect(output).toBeDisabled();
  await uncached.click();

  // Hiding both series in Totals (leaving only the cache overlay) must
  // restore a line when switching to Tokens/sec, which has no overlay.
  await chart.getByRole("button", { name: "Totals" }).click();
  await cacheRate.click();
  await uncached.click();
  await output.click();
  await expect(uncached).toHaveAttribute("aria-pressed", "false");
  await expect(output).toHaveAttribute("aria-pressed", "false");
  await chart.getByRole("button", { name: "Tokens/sec" }).click();
  await expect(uncached).toHaveAttribute("aria-pressed", "true");
  await expect(output).toHaveAttribute("aria-pressed", "false");
  await expect(throughput).toHaveAttribute("aria-valuetext", /Uncached input: 600 t\/s Cached input: 50 tokens/);
});
