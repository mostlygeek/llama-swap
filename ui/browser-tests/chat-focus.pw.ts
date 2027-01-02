import { expect, test } from "@playwright/test";

for (const touch of [false, true]) {
  test.describe(touch ? "touch screen" : "mouse", () => {
    test.use({ isMobile: touch, hasTouch: touch });

    test(`the end of a reply ${touch ? "leaves the keyboard closed" : "focuses the message box"}`, async ({ page }) => {
      await page.addInitScript(() => localStorage.setItem("playground-selected-model", '"test-model"'));
      await page.route("**/v1/chat/completions", (route) =>
        route.fulfill({
          contentType: "text/event-stream",
          body: 'data: {"choices":[{"delta":{"content":"Hello there"}}]}\n\ndata: [DONE]\n\n',
        }),
      );
      await page.goto("/browser-tests/chat-focus.html");
      const composer = page.getByPlaceholder("Type a message...");
      await composer.fill("Hi");
      await composer.press("Enter");

      await expect(page.getByTitle("Regenerate response")).toBeAttached();
      await expect(composer).toBeEnabled();
      if (touch) await expect(composer).not.toBeFocused();
      else await expect(composer).toBeFocused();
    });
  });
}
