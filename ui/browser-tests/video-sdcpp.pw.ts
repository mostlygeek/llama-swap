import { readFile } from "node:fs/promises";
import { expect, test, type Page } from "@playwright/test";

const capabilities = {
  samplers: ["euler", "euler_a", "heun"],
  schedulers: ["discrete", "simple"],
  preview_modes: ["none", "proj", "tae", "vae"],
  loras: [{ name: "turbo", path: "turbo.safetensors" }],
  output_formats_by_mode: { vid_gen: ["webm", "webp", "avi", "mp4"] },
  defaults_by_mode: {
    vid_gen: { width: 864, height: 480, video_frames: 56, fps: 24, sample_params: { sample_steps: 20, guidance: { txt_cfg: 1 } } },
  },
  features_by_mode: { vid_gen: { init_image: true, control_frames: false, high_noise_sample_params: false, lora: true } },
};

const errors: string[] = [];
test.beforeEach(() => { errors.length = 0; });
test.afterEach(() => expect(errors).toEqual([]));

async function open(page: Page) {
  page.on("pageerror", (error) => errors.push(error.message));
  const video = (await readFile("../cmd/fake-model/testdata/videos/video.mp4")).toString("base64");
  const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
  const server = { status: "generating", requests: [] as Record<string, unknown>[], cancels: 0, capabilities: 0, mime: "video/mp4" };
  await page.route("**/sdcpp/v1/capabilities?model=test-video", (route) => {
    server.capabilities++;
    return route.fulfill({ json: capabilities });
  });
  await page.route("**/sdcpp/v1/vid_gen", (route) => {
    server.requests.push(route.request().postDataJSON());
    return route.fulfill({ status: 202, json: { id: "job_1", status: "queued" } });
  });
  await page.route("**/sdcpp/v1/jobs/job_1", (route) => route.fulfill({
    json: server.status === "completed"
      ? { id: "job_1", status: "completed", result: { b64_json: video, mime_type: server.mime } }
      : {
          id: "job_1",
          status: server.status,
          progress: { stage: "sampling", completed: 5, total: 20 },
          preview: { b64_json: pixel },
        },
  }));
  await page.route("**/sdcpp/v1/jobs/job_1/cancel", (route) => {
    server.cancels++;
    return route.fulfill({ json: { id: "job_1", status: "generating" } });
  });
  await page.addInitScript(() => {
    localStorage.setItem("playground-video-model", '"test-video"');
    if (!localStorage.getItem("playground-video-api-mode")) localStorage.setItem("playground-video-api-mode", '"sdcpp"');
  });
  await page.goto("/browser-tests/video.html");
  return { server, pixel: Buffer.from(pixel, "base64") };
}

const generate = async (page: Page) => {
  await page.getByPlaceholder("Describe the video").fill("a red ball");
  await page.getByRole("button", { name: "Generate", exact: true }).click();
};

test("TestVideoSdcpp_SettingsAreSentAndSaved", async ({ page }) => {
  const { server, pixel } = await open(page);
  await page.getByRole("button", { name: "Settings" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByLabel("Width", { exact: true })).toHaveAttribute("placeholder", "864");

  await dialog.getByLabel("Steps", { exact: true }).first().fill("8");
  await dialog.getByLabel("CFG scale").pressSequentially("1.5");
  await dialog.getByLabel("Sampler").click();
  await page.getByRole("option", { name: "heun" }).click();
  await dialog.getByText("Images, video and audio").click();
  await dialog.getByLabel("First frame").setInputFiles({ name: "first.png", mimeType: "image/png", buffer: pixel });
  await expect(dialog.getByText("first.png")).toBeVisible();
  await expect(dialog.getByLabel("Control frames")).toBeDisabled();
  await dialog.getByText("LoRAs", { exact: true }).click();
  await dialog.getByLabel("Add a LoRA").click();
  await page.getByRole("option", { name: "turbo" }).click();
  await dialog.getByRole("button", { name: "Done" }).click();
  await expect(page.getByRole("button", { name: "Settings (5)" })).toBeVisible();

  await page.getByLabel("Video size").click();
  await page.getByRole("option", { name: "1280x704 (20:11)" }).click();
  await page.getByLabel("frames").fill("22");

  server.status = "completed";
  await generate(page);
  await expect(page.locator("video")).toBeVisible();
  expect(server.requests).toEqual([{
    model: "test-video",
    prompt: "a red ball",
    preview: "proj",
    width: 1280,
    height: 704,
    video_frames: 22,
    sample_params: { sample_steps: 8, sample_method: "heun", guidance: { txt_cfg: 1.5 } },
    init_image: `data:image/png;base64,${pixel.toString("base64")}`,
    lora: [{ path: "turbo.safetensors", multiplier: 1, is_high_noise: false }],
  }]);
  expect(server.capabilities).toBe(1);

  await page.reload();
  await expect(page.getByLabel("Video size")).toHaveText("1280x704");
  await page.getByRole("button", { name: "Settings (6)" }).click();
  await dialog.getByRole("button", { name: "Reset" }).click();
  await dialog.getByRole("button", { name: "Done" }).click();
  await generate(page);
  await expect.poll(() => server.requests.length).toBe(2);
  expect(server.requests[1]).toEqual({ model: "test-video", prompt: "a red ball", preview: "proj" });
});

test("TestVideoSdcpp_ReloadFollowsTheJobWithItsOwnApi", async ({ page }) => {
  const { server } = await open(page);
  await generate(page);
  await expect(page.getByText("Generating video, sampling... 25%")).toBeVisible();
  await expect(page.getByAltText("Preview of the unfinished video")).toBeVisible();

  await page.evaluate(() => localStorage.setItem("playground-video-api-mode", '"openai"'));
  await page.reload();
  await expect(page.getByText("Generating video, sampling... 25%")).toBeVisible();
  await page.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toBeVisible();
  expect(server.cancels).toBe(1);
});

test("TestVideoSdcpp_AviIsOfferedForDownload", async ({ page }) => {
  const { server } = await open(page);
  server.status = "completed";
  server.mime = "video/x-msvideo";
  await generate(page);
  await expect(page.getByText("Browsers cannot play AVI")).toBeVisible();
  await expect(page.getByLabel("Download video")).toHaveAttribute("download", "job_1.avi");
});

test("TestVideoSdcpp_GenerateWaitsForSelectedFiles", async ({ page }) => {
  // Reads finish only when the test says so.
  await page.addInitScript(() => {
    const read = FileReader.prototype.readAsDataURL;
    const held: (() => void)[] = [];
    FileReader.prototype.readAsDataURL = function (file) { held.push(() => read.call(this, file)); };
    Object.assign(window, { finishReads: () => held.splice(0).forEach((start) => start()) });
  });
  const finishReads = () => page.evaluate(() => (window as unknown as { finishReads(): void }).finishReads());
  const { server, pixel } = await open(page);
  server.status = "completed";
  const select = (name: string) =>
    page.getByRole("dialog").getByLabel("First frame").setInputFiles({ name, mimeType: "image/png", buffer: pixel });
  const generateButton = page.getByRole("button", { name: "Generate", exact: true });

  await page.getByPlaceholder("Describe the video").fill("a red ball");
  await page.getByRole("button", { name: "Settings" }).click();
  await page.getByText("Images, video and audio").click();
  await select("dropped.png");
  await page.getByRole("button", { name: "Reset" }).click();
  await select("kept.png");
  await page.getByRole("button", { name: "Done" }).click();
  await expect(generateButton).toBeDisabled();
  await page.getByPlaceholder("Describe the video").press("Enter");

  const chooseApi = async (name: string) => {
    await page.getByLabel("Video API").click();
    await page.getByRole("option", { name }).click();
  };
  await chooseApi("OpenAI");
  await expect(generateButton).toBeEnabled();
  await chooseApi("SD.cpp");
  await expect(generateButton).toBeDisabled();

  await finishReads();
  await expect(generateButton).toBeEnabled();
  await page.getByRole("button", { name: "Settings (1)" }).click();
  await page.getByText("Images, video and audio").click();
  await expect(page.getByText("kept.png")).toBeVisible();
  await page.getByRole("button", { name: "Reset" }).click();

  await select("late.png");
  await page.getByRole("button", { name: "Reset" }).click();
  await finishReads();
  await page.getByRole("button", { name: "Done" }).click();
  await generateButton.click();
  await expect(page.locator("video")).toBeVisible();
  expect(server.requests).toEqual([{ model: "test-video", prompt: "a red ball", preview: "proj" }]);
});
