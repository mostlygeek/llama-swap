import { expect, test, type Page } from "@playwright/test";

function row(page: Page, id: string) {
  return page.getByRole("row").filter({ has: page.getByRole("cell", { name: id, exact: true }) });
}

test("a short peer name opens the peer model even with a local namesake", async ({ page }) => {
  await page.route("**/logs/stream/**", (route) => route.fulfill({ status: 204 }));
  await page.goto("/browser-tests/activity-table.html");
  await row(page, "42").getByRole("link", { name: "qwen", exact: true }).click();
  await expect(page).toHaveURL(/#\/models\/kitchen%2Fqwen$/);
  await expect(page.getByRole("button", { name: "Copy kitchen/qwen" })).toBeVisible();
});

test("activity links follow the peer catalog and leave local names alone", async ({ page }) => {
  await page.goto("/browser-tests/activity-table.html");
  const link = (name: string) => page.getByRole("link", { name, exact: true });
  await expect(link("local/model")).toHaveAttribute("href", "#/models/local%2Fmodel");
  await expect(row(page, "41").getByRole("link")).toHaveAttribute("href", "#/models/kitchen%2Fqwen");
  await expect(link("org/qwen")).toHaveAttribute("href", "#/models/kitchen%2Forg%2Fqwen");
  await expect(link("remote/foo")).toHaveAttribute("href", "#/models/remote%2Fremote%2Ffoo");
  await expect(row(page, "37").getByRole("link")).toHaveCount(0);

  await page.getByRole("button", { name: "Update models" }).click();
  await expect(link("qwen")).toHaveCount(0);
  await expect(row(page, "42").getByText("qwen", { exact: true })).toBeVisible();
  await expect(link("remote/foo")).toHaveAttribute("href", "#/models/remote%2Ffoo");
});
