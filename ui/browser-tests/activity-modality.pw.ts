import { expect, test, type Page } from "@playwright/test";

const tokens = {
  cache_tokens: -1, draft_tokens: -1, draft_acc_tokens: -1, draft_rounds: -1, input_tokens: 5, output_tokens: 7,
  reasoning_tokens: -1, prompt_ms: -1, decode_ms: -1, queue_ms: -1, cache_restore_ms: -1, prompt_per_second: -1, tokens_per_second: -1,
};
const row = (id: number, model: string, task: string, task_results?: Record<string, number>, task_status = "completed") => ({
  id, model, task, task_status, task_results, tokens, timestamp: "2026-12-31T12:00:00Z", src: "ip:1", req_path: "/v1/x",
  resp_content_type: "application/json", resp_status_code: 200, duration_ms: 3000, has_capture: false,
});
const rows = [
  row(4, "movie", "video_generation", undefined, "interrupted"),
  row(3, "movie", "video_generation", { seconds: 1.04, width: 512, height: 320, steps: 8 }),
  row(2, "painter", "image_generation", { count: 2, width: 1024, height: 768, steps: 12 }),
  row(1, "talker", "chat"),
];

/** Serves the rows like the API does and returns the requests made. */
async function mockAPI(page: Page, recorded = rows): Promise<URL[]> {
  const requests: URL[] = [];
  await page.route("**/api/metrics/**", async (route) => {
    const url = new URL(route.request().url());
    requests.push(url);
    const tasks = url.searchParams.getAll("task");
    const selected = recorded.filter((entry) => !tasks.length || tasks.includes(entry.task));
    if (url.pathname.endsWith("/activity")) {
      await route.fulfill({ json: { data: selected, page: 1, limit: 25, total: selected.length, total_pages: 1 } });
      return;
    }
    const usage = {
      requests: selected.length, http_errors: 0, input_tokens: 200, output_tokens: 60, cache_tokens: 0,
      timed_input_tokens: 0, timed_output_tokens: 0, prompt_ms: 0, decode_ms: 0,
      completed: selected.filter((entry) => entry.task_status === "completed").length,
      failed: selected.filter((entry) => entry.task_status !== "completed").length,
      completed_ms: 3000, items: 2, items_ms: 3000, media_seconds: 1.5, media_ms: 3000,
    };
    await route.fulfill({
      json: {
        start: 0, end: 300, bucket_seconds: 300, buckets: [{ start: 0, ...usage }], models: [{ model: "m", ...usage }],
        task_requests: Object.fromEntries(selected.map(({ task }) => [task, [selected.filter((entry) => entry.task === task).length]])),
        recorded_models: [], recorded_tasks: [...new Set(recorded.map((entry) => entry.task))],
        sizes: tasks.length ? [{ width: 512, height: 320, items: 1 }] : undefined,
      },
    });
  });
  await page.goto("/browser-tests/activity-modality.html");
  return requests;
}

const heading = (page: Page, name: string) => page.getByRole("heading", { name, exact: true });
const modalityButton = (page: Page, name: string) =>
  page.getByRole("group", { name: "Modality" }).getByRole("button", { name, exact: true });

test("graphs suit the chosen modality", async ({ page }) => {
  const requests = await mockAPI(page);
  const choices = page.getByRole("group", { name: "Modality" }).getByRole("button");
  await expect(choices).toHaveText(["All", "Text", "Images", "Video"]);
  await expect(heading(page, "Token usage")).toBeVisible();
  const taskTypes = page.getByRole("slider", { name: "Task types by time" });
  await expect(taskTypes).toHaveAttribute("aria-valuetext", /Text: 1 Images: 1 Video: 2$/);

  await page.getByRole("button", { name: "Text", exact: true }).first().click();
  await expect(taskTypes).toHaveCount(0);
  await expect(heading(page, "Token usage")).toBeVisible();

  await page.getByRole("button", { name: "Images", exact: true }).click();
  await expect(heading(page, "Time per image")).toBeVisible();
  await expect(heading(page, "Token usage")).toHaveCount(0);
  await expect(page.getByText("512×320")).toBeVisible();
  expect(requests.at(-1)!.searchParams.getAll("task")).toEqual(["image_generation", "image_edit"]);

  await page.getByRole("button", { name: "Video", exact: true }).click();
  await expect(heading(page, "Time per second of video")).toBeVisible();
  await expect(page.getByRole("slider", { name: "Time per second of video by time" })).toHaveAttribute("aria-valuetext", /: 2 s/);
  await expect(page.getByText("1 failed, 0 cancelled")).toBeVisible();

  await page.reload();
  await expect(heading(page, "Time per second of video")).toBeVisible();
});

test("a model with one modality shows it without choosing", async ({ page }) => {
  await mockAPI(page, rows.filter((entry) => entry.task === "image_generation"));
  await expect(heading(page, "Time per image")).toBeVisible();
  await expect(page.getByRole("group", { name: "Modality" })).toHaveCount(0);
});

test("each view remembers its own modality and tab", async ({ page }) => {
  const requests = await mockAPI(page);

  await modalityButton(page, "Images").click();
  await expect(heading(page, "Time per image")).toBeVisible();
  expect(requests.at(-1)!.searchParams.getAll("task")).toEqual(["image_generation", "image_edit"]);

  await page.getByRole("tab", { name: "Table" }).click();
  await modalityButton(page, "Video").click();
  await expect(page.getByRole("cell", { name: "1.04s" })).toBeVisible();
  await expect(page.getByRole("cell", { name: "talker" })).toHaveCount(0);

  await page.getByRole("tab", { name: "Graphs" }).click();
  await expect(heading(page, "Time per image")).toBeVisible();
  await expect(heading(page, "Time per second of video")).toHaveCount(0);

  await page.getByRole("tab", { name: "Table" }).click();
  await expect(page.getByRole("cell", { name: "1.04s" })).toBeVisible();
  await page.reload();
  await expect(page.getByRole("tab", { name: "Table" })).toHaveAttribute("aria-selected", "true");
  await expect(page.getByRole("cell", { name: "1.04s" })).toBeVisible();
  await expect(page.getByRole("cell", { name: "talker" })).toHaveCount(0);
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("activity-tab")!))).toBe("table");
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("activity-modalities")!)))
    .toEqual({ graphs: "image", table: "video" });
});

test("the old shared modality seeds every view", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("activity-modality", JSON.stringify("video")));
  await mockAPI(page);
  await expect(heading(page, "Time per second of video")).toBeVisible();

  await modalityButton(page, "Images").click();
  await expect(heading(page, "Time per image")).toBeVisible();
  await page.reload();
  await expect(heading(page, "Time per image")).toBeVisible();
  expect(await page.evaluate(() => JSON.parse(localStorage.getItem("activity-modalities")!)))
    .toEqual({ graphs: "image", diagnostics: "video", table: "video" });
});

test("the table filters and groups by modality", async ({ page }) => {
  await mockAPI(page);
  await page.getByRole("tab", { name: "Table" }).click();
  await expect(page.getByRole("cell", { name: "2 × 1024×768 · 12 steps" })).toBeVisible();
  await expect(page.getByRole("cell", { name: "interrupted" })).toBeVisible();

  await page.getByRole("button", { name: "Group by modality" }).click();
  const tables = page.locator('[data-slot="card"]').filter({ has: page.getByTitle("Select columns") });
  await expect(tables).toHaveCount(3);
  await expect(tables.nth(0)).toContainText("Text (1)");
  await expect(tables.nth(0).getByRole("columnheader", { name: "Decode" })).toBeVisible();
  await expect(tables.nth(1)).toContainText("Images (1)");
  await expect(tables.nth(2)).toContainText("Video (2)");
  await expect(tables.nth(2).getByRole("columnheader", { name: "Length" })).toBeVisible();
  await expect(tables.nth(2).getByRole("columnheader", { name: "Decode" })).toHaveCount(0);

  await page.getByRole("button", { name: "Video", exact: true }).click();
  await expect(tables).toHaveCount(1);
  await expect(tables.getByRole("cell", { name: "1.04s" })).toBeVisible();
  await expect(tables.getByRole("cell", { name: "talker" })).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Group by modality" })).toHaveCount(0);
});
