import { expect, test } from "@playwright/test";

const HUGE_PROMPT = "Write a few sentences about the history of computing.\n".repeat(2000);

test.beforeEach(async ({ page }) => {
  await page.goto("/browser-tests/concurrency-prompt.html");
  await page.locator("#concurrency-prompt").fill(HUGE_PROMPT);
});

test("TestConcurrency_HugePromptStaysInsideTheViewport", async ({ page }) => {
  const prompt = page.locator("#concurrency-prompt");
  const viewport = page.viewportSize()!;

  // The textarea caps its height and scrolls inside instead of growing
  // with the content and pushing the rest of the page off-screen.
  const box = (await prompt.boundingBox())!;
  expect(box.height).toBeLessThanOrEqual(viewport.height * 0.5 + 1);

  expect(
    await prompt.evaluate((el) => {
      el.scrollTop = 0;
      el.scrollTop = el.scrollHeight;
      return el.scrollTop;
    })
  ).toBeGreaterThan(0);

  // The controls that used to be pushed below the fold stay reachable.
  await expect(page.getByRole("button", { name: /Go/ })).toBeInViewport();
  await expect(page.locator("#concurrency-max-tokens")).toBeInViewport();
});

test("TestConcurrency_PromptTextareaIsVerticallyResizable", async ({ page }) => {
  await expect(page.locator("#concurrency-prompt")).toHaveCSS("resize", "vertical");
});