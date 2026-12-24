import { readFile } from "node:fs/promises";
import { expect, test, type Page } from "@playwright/test";

const savedJob = (page: Page) => page.evaluate(() => JSON.parse(localStorage.getItem("playground-video-job") ?? "null"));

async function mockVideos(page: Page) {
  const video = await readFile("../cmd/fake-model/testdata/videos/video.mp4");
  const server = { creates: 0, deletes: 0, status: 502, deleteStatus: 200, job: "completed" };
  await page.route("**/v1/videos", (route) => {
    server.creates++;
    return route.fulfill({ json: { id: "video_1", status: "queued", progress: 0 } });
  });
  await page.route("**/v1/videos/video_1", (route) => {
    if (route.request().method() === "DELETE") {
      server.deletes++;
      return route.fulfill({ status: server.deleteStatus, json: {} });
    }
    return route.fulfill({ status: server.status, json: { id: "video_1", status: server.job, progress: 100 } });
  });
  await page.route("**/v1/videos/video_1/content", (route) => route.fulfill({ contentType: "video/mp4", body: video }));
  return server;
}

/** Creates a job whose status requests fail until the tab gives up. */
async function loseContact(page: Page) {
  await page.addInitScript(() => localStorage.setItem("playground-video-model", '"test-video"'));
  await page.clock.install();
  await page.goto("/browser-tests/video.html");
  await page.getByPlaceholder("Describe the video").fill("a red ball");
  await page.getByRole("button", { name: "Generate", exact: true }).click();
  const checkAgain = page.getByRole("button", { name: "Check again" });
  await expect(async () => {
    await page.clock.runFor(2_000);
    await expect(checkAgain).toBeVisible({ timeout: 50 });
  }).toPass();
  expect(await savedJob(page)).toEqual({ api: "openai", id: "video_1" });
  return checkAgain;
}

test("TestVideo_CheckAgainFindsTheSameJob", async ({ page }) => {
  const server = await mockVideos(page);
  const checkAgain = await loseContact(page);
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toHaveCount(0);
  await page.getByPlaceholder("Describe the video").press("Shift+Enter");
  await page.getByPlaceholder("Describe the video").press("Enter");
  expect(server.creates).toBe(1);

  server.status = 200;
  await checkAgain.click();
  await expect(page.locator("video")).toBeVisible();
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toBeVisible();
  expect(server.creates).toBe(1);
  expect(server.deletes).toBe(0);
});

test("TestVideo_DiscardDeletesTheJob", async ({ page }) => {
  const server = await mockVideos(page);
  await loseContact(page);
  const discard = page.getByRole("button", { name: "Discard" });

  server.deleteStatus = 502;
  await discard.click();
  await expect.poll(() => server.deletes).toBe(1);
  await expect(discard).toBeVisible();
  expect(await savedJob(page)).toEqual({ api: "openai", id: "video_1" });

  server.deleteStatus = 200;
  await discard.click();
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toBeVisible();
  expect(server.deletes).toBe(2);
  expect(await savedJob(page)).toBeNull();
});

test("TestVideo_EndedJobDoesNotBlockGenerate", async ({ page }) => {
  const server = await mockVideos(page);
  const checkAgain = await loseContact(page);
  server.status = 200;
  server.job = "expired";
  await checkAgain.click();
  await expect(page.getByText("Video generation ended as expired")).toBeVisible();
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toBeVisible();
  expect(await savedJob(page)).toBeNull();
});

test("TestVideo_FollowsAJobSavedAsAnIdOnly", async ({ page }) => {
  const server = await mockVideos(page);
  server.status = 200;
  await page.addInitScript(() => localStorage.setItem("playground-video-job", '"video_1"'));
  await page.goto("/browser-tests/video.html");
  await expect(page.locator("video")).toBeVisible();
  expect(server.creates).toBe(0);
});
