import { expect, test } from "@playwright/test";

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("playground-image-model", '"test-image"');
    localStorage.setItem("playground-image-api-mode", '"sdcpp"');
  });
});

test("TestImageSdcpp_SettingsPreviewAndBatch", async ({ page }) => {
  const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==";
  let request;
  let completed = false;
  await page.route("**/sdcpp/v1/capabilities?model=test-image", route => route.fulfill({
    json: { defaults_by_mode: { img_gen: { width: 512 }, vid_gen: { width: 832 } } },
  }));
  await page.route("**/sdcpp/v1/img_gen", route => {
    request = route.request().postDataJSON();
    return route.fulfill({ status: 202, json: { id: "job_1", status: "queued" } });
  });
  await page.route("**/sdcpp/v1/jobs/job_1", route => {
    const json = completed
      ? { status: "completed", result: { output_format: "png", images: [{ b64_json: pixel }, { b64_json: pixel }] } }
      : { status: "generating", progress: { stage: "sampling", completed: 1, total: 4 }, preview: { b64_json: pixel } };
    return route.fulfill({ json: { id: "job_1", ...json } });
  });
  await page.goto("/browser-tests/image.html");
  await page.getByRole("button", { name: "Settings" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByLabel("Width", { exact: true })).toHaveAttribute("placeholder", "512");
  await expect(dialog.getByLabel("VACE strength")).toHaveCount(0);
  await dialog.getByLabel("Images", { exact: true }).fill("2");
  await dialog.getByRole("button", { name: "Done" }).click();
  const size = page.getByLabel("Image size");
  await expect(size).toHaveText("Default size");
  await size.click();
  await page.getByRole("option", { name: "512x512" }).click();
  await expect(page.getByRole("button", { name: "Settings (3)" })).toBeVisible();
  await page.getByPlaceholder("Describe the image").fill("a red ball");
  await page.getByRole("button", { name: "Generate", exact: true }).click();
  await expect(page.getByAltText("Generation preview")).toBeVisible();
  await expect(page.getByRole("progressbar", { name: "Image progress" })).toHaveAttribute("aria-valuenow", "25");
  await expect(page.getByRole("status")).toContainText("sampling... 25%");
  completed = true;
  expect(request).toMatchObject({ model: "test-image", prompt: "a red ball", batch_count: 2, width: 512, height: 512, preview: "proj" });
  await expect(page.getByAltText("AI generated content 2")).toBeVisible();
});

test("TestImageSdcpp_ResumeAndCheckAgain", async ({ page }) => {
  let submits = 0;
  let offline = false;
  let ready = false;
  await page.route("**/sdcpp/v1/img_gen", route => {
    submits++;
    return route.fulfill({ status: 202, json: { id: "saved", status: "queued" } });
  });
  await page.route("**/sdcpp/v1/jobs/saved", route => {
    if (offline) return route.fulfill({ status: 503, body: "offline" });
    return route.fulfill({ json: ready
      ? { id: "saved", status: "completed", result: { images: [{ b64_json: "YQ==" }] } }
      : { id: "saved", status: "generating", progress: { stage: "sampling" } } });
  });
  await page.goto("/browser-tests/image.html");
  await page.getByPlaceholder("Describe the image").fill("a cat");
  await page.getByRole("button", { name: "Generate", exact: true }).click();
  await expect(page.getByText("sampling", { exact: false })).toBeVisible();
  offline = true;
  await page.reload();
  const retry = page.getByRole("button", { name: "Check again" });
  await expect(retry).toBeVisible({ timeout: 15000 });
  await expect(page.getByRole("button", { name: "Discard" })).toBeVisible();
  await expect(page.getByText(/Generation API error: 503/)).toBeVisible();
  offline = false;
  ready = true;
  await retry.click();
  await expect(page.getByAltText("AI generated content")).toHaveAttribute("src", "data:image/png;base64,YQ==");
  expect(submits).toBe(1);
  expect(await page.evaluate(() => localStorage.getItem("playground-image-job"))).toBe("null");
});

test("TestImageSdcpp_IgnoresUploadFromPreviousModel", async ({ page }) => {
  await page.addInitScript(() => {
    const read = FileReader.prototype.readAsDataURL;
    FileReader.prototype.readAsDataURL = function (file) {
      Object.assign(window, { finishRead: () => read.call(this, file) });
    };
  });
  await page.route("**/sdcpp/v1/capabilities?*", route => route.fulfill({ json: {} }));
  await page.goto("/browser-tests/image.html");
  await page.getByPlaceholder("Describe the image").fill("a cat");
  const settings = page.getByRole("button", { name: "Settings" });
  await settings.click();
  await page.getByText("Image inputs").click();
  await page.getByLabel("Initial image").setInputFiles({
    name: "previous.png", mimeType: "image/png", buffer: Buffer.from("sample"),
  });
  await page.getByRole("button", { name: "Done" }).click();
  const generate = page.getByRole("button", { name: "Generate", exact: true });
  await expect(generate).toBeDisabled();
  await page.getByLabel("Image API").click();
  await page.getByRole("option", { name: "OpenAI", exact: true }).click();
  await page.getByRole("combobox", { name: "Model" }).fill("second");
  await page.getByRole("option", { name: "second-image" }).click();
  await page.getByRole("combobox", { name: "Model" }).fill("test");
  await page.getByRole("option", { name: "test-image" }).click();
  await page.getByLabel("Image API").click();
  await page.getByRole("option", { name: "SD.cpp", exact: true }).click();
  await page.evaluate(() => (window as unknown as { finishRead(): void }).finishRead());
  await expect(generate).toBeEnabled();
  await settings.click();
  await page.getByText("Image inputs").click();
  await expect(page.getByLabel("Initial image")).toBeVisible();
  await expect(page.getByText("previous.png")).toHaveCount(0);
});

test("TestImageSdcpp_MenusOnShortScreens", async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 420 });
  await page.goto("/browser-tests/image.html?manyModels");
  await page.getByRole("combobox", { name: "Model" }).click();
  const models = page.locator("[data-combobox-viewport]");
  await expect(models).toHaveCSS("scrollbar-width", "auto");
  const lastModel = models.getByRole("option").last();
  await expect(page.getByRole("listbox")).toBeInViewport({ ratio: 0.99 });
  await expect(lastModel).not.toBeInViewport();
  await models.hover();
  await page.mouse.wheel(0, 3000);
  await expect(lastModel).toBeInViewport();
  await page.keyboard.press("Escape");

  await page.getByLabel("Image size").click();
  await expect(page.locator("[data-select-viewport]")).toHaveCSS("scrollbar-width", "auto");
  await expect(page.locator('[data-select-content][data-state="open"]')).toBeInViewport({ ratio: 0.99 });
  await page.keyboard.press("End");
  await expect(page.getByRole("option", { name: "1024x1792 (SDXL)" })).toBeInViewport();
});

test("TestImageSdcpp_ScrollLongLoRAList", async ({ page }) => {
  const loras = Array.from({ length: 60 }, (_, i) => ({ name: "LoRA " + i, path: i + ".safetensors" }));
  await page.route("**/sdcpp/v1/capabilities?model=test-image", route => route.fulfill({ json: { loras } }));
  await page.goto("/browser-tests/image.html");
  await page.getByRole("button", { name: "Settings" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByText("LoRAs", { exact: true }).click();
  const picker = dialog.getByRole("combobox", { name: "Add a LoRA" });
  await picker.click();

  const list = page.getByRole("listbox");
  const last = list.getByRole("option", { name: "LoRA 59" });
  await expect(list.locator("[data-combobox-viewport]")).toHaveCSS("scrollbar-width", "auto");
  await expect(list).toBeInViewport({ ratio: 0.99 });
  await expect(last).not.toBeInViewport();
  await list.hover();
  await page.mouse.wheel(0, 3000);
  await expect(last).toBeInViewport();
  await last.click();
  await expect(dialog.getByText("LoRA 59", { exact: true })).toBeVisible();
  await expect(picker).toHaveValue("");
  await picker.fill("ra 42");
  await expect(list.getByRole("option")).toHaveText(["LoRA 42"]);
  await picker.press("Enter");
  await expect(dialog.getByLabel("LoRA strength")).toHaveCount(2);
  await expect(picker).toHaveValue("");
  await picker.click();
  await expect(list.getByRole("option")).toHaveCount(60);
});

test("TestImageSdapi_SearchAvailableLoRAs", async ({ page }) => {
  await page.route("**/sdapi/v1/loras?model=test-image", route => route.fulfill({
    json: [{ name: "Soft light", path: "soft.safetensors" }, { name: "Film", path: "film.safetensors" }],
  }));
  await page.goto("/browser-tests/image.html");
  await page.getByLabel("Image API").click();
  await page.getByRole("option", { name: "SDAPI", exact: true }).click();
  await page.getByRole("button", { name: "Settings" }).click();
  await page.getByRole("button", { name: "Load LoRAs" }).click();
  const picker = page.getByRole("combobox", { name: "Add a LoRA" });
  await picker.fill("light");
  await page.getByRole("option", { name: "Soft light" }).click();
  await picker.click();
  await expect(page.getByRole("option")).toHaveText(["Film"]);
  await picker.fill("light");
  await expect(page.getByText("No matching LoRAs")).toBeVisible();
  await picker.press("Escape");
  await expect(picker).toHaveValue("");
  await page.getByRole("button", { name: "Remove LoRA" }).click();
  await picker.click();
  await expect(page.getByRole("option")).toHaveText(["Soft light", "Film"]);
});

test("TestImageSdcpp_DiscardUnfinished", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("playground-image-job", JSON.stringify("missing")));
  await page.route("**/sdcpp/v1/jobs/missing", route => route.fulfill({ json: { id: "missing", status: "completed" } }));
  await page.route("**/sdcpp/v1/jobs/missing/cancel", route => route.fulfill({ status: 404 }));
  await page.goto("/browser-tests/image.html");
  await page.getByRole("button", { name: "Discard" }).click();
  await expect(page.getByRole("button", { name: "Generate", exact: true })).toBeVisible();
  expect(await page.evaluate(() => localStorage.getItem("playground-image-job"))).toBe("null");
});
