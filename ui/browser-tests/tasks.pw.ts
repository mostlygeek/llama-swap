import { expect, test } from "@playwright/test";

test("download task can pause, resume, and choose each cancel action", async ({ page }) => {
  await page.goto("/browser-tests/tasks.html");
  await page.getByRole("button", { name: "Pause" }).click();
  await expect(page.getByText("Paused")).toBeVisible();
  await page.getByRole("button", { name: "Resume" }).click();
  await expect(page.getByText("Running")).toBeVisible();

  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByRole("button", { name: "Keep downloading" }).click();
  await expect(page.getByTestId("task-actions")).toHaveText("[\"pause:download-1\",\"resume:download-1\"]");

  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByRole("button", { name: "Cancel, keep partial" }).click();
  await page.getByRole("button", { name: "Cancel", exact: true }).click();
  await page.getByRole("button", { name: "Cancel and delete partial" }).click();
  await page.getByRole("button", { name: "Finish move" }).click();
  await expect(page.getByTestId("task-actions")).toHaveText("[\"pause:download-1\",\"resume:download-1\",\"cancel:download-1:false\",\"cancel:download-1:true\",\"finish-move:move-1\"]");
});
