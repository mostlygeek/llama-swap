import { expect, test } from "@playwright/test";
import { mkdirSync } from "node:fs";
import { resolve } from "node:path";

test("support chat stays mounted across navigation and is keyboard, reload, and mobile usable", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("playground-docs-model", JSON.stringify("support-test")));
  await page.route("**/v1/models", (route) => route.fulfill({ json: { data: [{ id: "support-test", name: "Support test", context_length: 4096, capabilities: ["function_calling"] }] } }));
  await page.route("**/api/mcp", async (route) => {
    const request = route.request().postDataJSON();
    await route.fulfill({ json: { jsonrpc: "2.0", id: request.id, result: { tools: [{ name: "docs_search", description: "Search docs", inputSchema: { type: "object", properties: {} } }] } } });
  });

  await page.goto("/browser-tests/help-chat.html");
  const launcher = page.getByRole("button", { name: "Open support chat" });
  await expect(launcher).toBeVisible();
  await launcher.click();
  const chat = page.getByRole("dialog", { name: "Support chat" });
  await expect(chat).toBeVisible();
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("support-chat-open") ?? "false"))).toBe(true);
  await expect(chat).toHaveAttribute("aria-modal", "false");
  await expect(page.getByText("Page content")).toBeVisible();
  await expect(page.getByPlaceholder("Ask about llama-swap...")).toBeEnabled();
  await page.getByPlaceholder("Ask about llama-swap...").fill("draft survives navigation");

  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await expect(chat).toBeVisible();
  await expect(page.getByPlaceholder("Ask about llama-swap...")).toHaveValue("draft survives navigation");
  // Escape only closes the non-modal chat while focus is inside it.
  await page.getByPlaceholder("Ask about llama-swap...").focus();
  await page.keyboard.press("Escape");
  await expect(chat).toBeHidden();
  await expect(page.getByRole("button", { name: "Open support chat" })).toBeFocused();

  await page.reload({ waitUntil: "domcontentloaded" });
  await expect(page.getByRole("dialog", { name: "Support chat" })).toBeHidden();
  await page.getByRole("button", { name: "Open support chat" }).click();
  await page.getByRole("button", { name: "Help page" }).click();
  await expect(page.getByRole("dialog", { name: "Support chat" })).toHaveCSS("position", "absolute");

  const screenshots = resolve(process.cwd(), "../../handoff");
  mkdirSync(screenshots, { recursive: true });
  await page.screenshot({ path: resolve(screenshots, "h1a-desktop.png"), fullPage: true });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator("header").getByRole("button", { name: "Settings", exact: true }).click();
  await expect(page.getByRole("dialog", { name: "Support chat" })).toHaveCSS("position", "fixed");
  await expect(page.getByRole("dialog", { name: "Support chat" })).toHaveCSS("width", "390px");
  await expect(page.getByRole("button", { name: "Close support chat" })).toBeVisible();
  await page.screenshot({ path: resolve(screenshots, "h1a-mobile.png"), fullPage: true });
});
