import { expect, test, type Locator } from "@playwright/test";

async function expectScrollable(editor: Locator) {
  await expect(editor).toBeVisible();
  expect(await editor.evaluate((element) => {
    element.scrollTop = 0;
    element.scrollTop = element.scrollHeight;
    return element.scrollTop;
  })).toBeGreaterThan(0);
}

test("a long message scrolls inside the inline editor", async ({ page }) => {
  await page.goto("/browser-tests/chat-message.html");
  await page.getByTitle("Edit message").click();

  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expectScrollable(page.getByRole("textbox"));
  await expect(page.getByRole("button", { name: "Send" })).toBeInViewport();
});

test.describe("wide touch screen", () => {
  test.use({ viewport: { width: 800, height: 600 }, isMobile: true, hasTouch: true });

  test("the editor and its actions stay within the visual viewport", async ({ page }) => {
    await page.goto("/browser-tests/chat-message.html");
    await page.getByTitle("Edit message").tap();

    const dialog = page.getByRole("dialog", { name: "Edit message" });
    await expect(dialog).toBeVisible();

    const visibleHeight = 220;
    // Chrome on Android reduces the visual viewport when its keyboard opens.
    await page.evaluate((height) => {
      const viewport = window.visualViewport!;
      Object.defineProperty(viewport, "height", { value: height });
      viewport.dispatchEvent(new Event("resize"));
    }, visibleHeight);

    const editor = dialog.getByRole("textbox");
    const send = dialog.getByRole("button", { name: "Send" });
    await expect(dialog).toHaveCSS("height", `${visibleHeight}px`);
    await expectScrollable(editor);
    const editorBox = (await editor.boundingBox())!;
    const sendBox = (await send.boundingBox())!;
    expect(editorBox.y + editorBox.height).toBeLessThanOrEqual(sendBox.y);
    expect(sendBox.y + sendBox.height).toBeLessThanOrEqual(visibleHeight);

    await editor.fill("Edited message");
    await send.tap();
    await expect(page.locator("output")).toHaveText("Edited message");
  });
});
