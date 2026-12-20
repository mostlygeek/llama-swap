import { expect, test } from "@playwright/test";

test.use({
  launchOptions: { args: ["--use-angle=swiftshader", "--enable-unsafe-swiftshader"] },
  reducedMotion: "reduce",
});

test("TestEmbeddings_FastRequestsKeepActionsInPlace", async ({ page }) => {
  await page.addInitScript(() => localStorage.setItem("playground-embeddings-view", '"matrix"'));
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));

  let releaseResponse!: () => void;
  function holdResponse() {
    return new Promise<void>((resolve) => {
      releaseResponse = resolve;
    });
  }
  let response = holdResponse();
  await page.route("**/v1/embeddings", async (route) => {
    await response;
    await route.fulfill({
      json: { data: [{ index: 0, embedding: [0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7] }], usage: { total_tokens: 4 } },
    });
  });

  await page.goto("/browser-tests/embeddings.html");
  const prompt = page.getByPlaceholder("Text to embed...");
  const embed = page.getByRole("button", { name: "Embed", exact: true });
  const cancel = page.getByRole("button", { name: "Cancel", exact: true });
  const actions = [embed, page.getByRole("button", { name: "Random" }), page.getByRole("button", { name: "Clear" })];

  await prompt.fill("First line");
  await prompt.press("End");
  await prompt.press("Enter");
  await prompt.pressSequentially("Second line");
  await expect(prompt).toHaveValue("First line\nSecond line");
  const positions = await Promise.all(actions.map((action) => action.boundingBox()));

  const request = page.waitForRequest("**/v1/embeddings");
  await prompt.press("Shift+Enter");
  expect((await request).postDataJSON().input).toBe("First line\nSecond line");
  await expect(embed).toBeDisabled();
  await expect(cancel).toHaveCount(0);
  expect(await Promise.all(actions.map((action) => action.boundingBox()))).toEqual(positions);

  releaseResponse();
  await expect(embed).toBeEnabled();
  await expect(prompt).toBeFocused();
  await page.clock.fastForward(1000);
  await expect(cancel).toHaveCount(0);

  response = holdResponse();
  await prompt.press("Shift+Enter");
  await expect(embed).toBeDisabled();
  await expect(cancel).toHaveCount(0);
  await page.clock.fastForward(1000);
  await expect(cancel).toBeVisible();
  expect(await Promise.all(actions.map((action) => action.boundingBox()))).toEqual(positions);

  releaseResponse();
  await expect(embed).toBeEnabled();
  await expect(cancel).toHaveCount(0);

  const matrix = page.getByRole("application", { name: /Embedding values as/ });
  const selection = page.getByRole("status");
  await matrix.press("ArrowDown");
  await expect(selection).toHaveText("Row 2, column 1, index 3, value 0.4");
  await matrix.press("ArrowDown");
  await matrix.press("ArrowRight");
  await expect(selection).toHaveText("Row 3, column 1, index 6, value 0.7");
});

test("TestEmbeddings_DraftsAndAutoDoNotSurviveReload", async ({ page }) => {
  const requests: unknown[] = [];
  await page.route("**/v1/embeddings", async (route) => {
    requests.push(route.request().postDataJSON());
    await route.fulfill({ json: { data: [{ index: 0, embedding: [0.1, 0.2] }] } });
  });

  await page.addInitScript(() => {
    if (sessionStorage.getItem("draft-test-seeded")) return;
    sessionStorage.setItem("draft-test-seeded", "true");
    localStorage.setItem("playground-embeddings-input", '"Previous draft"');
    localStorage.setItem("playground-embeddings-comparison", '"Previous comparison"');
    localStorage.setItem("playground-embeddings-auto", "true");
    localStorage.setItem("playground-embeddings-split", "true");
  });
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.goto("/browser-tests/embeddings.html");

  const auto = page.getByRole("switch", { name: "Auto" });
  const split = page.getByRole("switch", { name: "Split view" });
  const primary = page.getByRole("textbox", { name: "Embedding A" });
  const comparison = page.getByRole("textbox", { name: "Embedding B" });
  await expect(auto).toHaveAttribute("aria-checked", "false");
  await expect(primary).toHaveValue("Gravity bends light around stars");
  await expect(comparison).toHaveValue("");
  await page.clock.fastForward(1000);
  expect(requests).toEqual([]);

  await comparison.fill("Hidden draft");
  await split.click();
  await page.getByRole("button", { name: "Clear", exact: true }).click();
  await split.click();
  await expect(comparison).toHaveValue("");

  await primary.fill("Current draft");
  await auto.click();
  await page.reload();
  await expect(auto).toHaveAttribute("aria-checked", "false");
  await expect(primary).toHaveValue("Gravity bends light around stars");
  await page.clock.fastForward(1000);
  expect(requests).toEqual([]);

  await primary.fill("Draft before sign-in");
  await comparison.fill("Comparison before sign-in");
  await auto.click();
  await page.route("**/api/ui/session", (route) => route.fulfill({ status: 401 }));
  await page.evaluate(async (authPath) => {
    const { checkSession } = await import(authPath);
    await checkSession();
  }, "/src/lib/uiAuth.ts");
  await expect(auto).toHaveAttribute("aria-checked", "false");
  await expect(primary).toHaveValue("Gravity bends light around stars");
  await expect(comparison).toHaveValue("");
  await page.clock.fastForward(1000);
  expect(requests).toEqual([]);
});

test.describe("embedding visualizations", () => {
  test("TestEmbeddings_WaitsForSharedThemesAndRedrawsWithKeyboardOrContextRestore", async ({ page }) => {
    await page.addInitScript(() => {
      const draw = WebGL2RenderingContext.prototype.drawElements;
      WebGL2RenderingContext.prototype.drawElements = function (...args) {
        if (this.canvas instanceof HTMLCanvasElement) {
          this.canvas.dataset.draws = String(Number(this.canvas.dataset.draws ?? 0) + 1);
        }
        draw.apply(this, args);
      };
    });
    let releaseThemes!: () => void;
    const themes = new Promise<void>((resolve) => { releaseThemes = resolve; });
    let themeRequests = 0;
    await page.route("**/v1/embeddings", async (route) => {
      const inputs = [route.request().postDataJSON().input].flat();
      if (inputs.length > 2) {
        themeRequests++;
        await themes;
      }
      await route.fulfill({ json: {
        model: "test-embedding",
        data: inputs.map((_, index) => ({ index, embedding: [0.1, 0.2] })),
      } });
    });

    await page.goto("/browser-tests/embeddings.html");
    const split = page.getByRole("switch", { name: "Split view" });
    await split.click();
    await page.getByRole("textbox", { name: "Embedding B" }).fill("Text to compare");
    await page.getByRole("button", { name: "Embed", exact: true }).click();
    const loading = page.getByText("Preparing visualization…", { exact: true });
    await expect(loading).toHaveCount(2);
    await expect.poll(() => themeRequests).toBe(1);
    await split.click();
    await expect(loading).toHaveCount(1);
    releaseThemes();
    await expect(loading).toHaveCount(0);
    expect(themeRequests).toBe(1);

    const scene = page.getByRole("application", { name: /Rotatable 3D bouquet/ });
    const canvas = scene.locator("canvas");
    const draws = async () => Number(await canvas.getAttribute("data-draws"));
    await expect.poll(draws).toBeGreaterThan(0);
    expect(await scene.getAttribute("tabindex")).toBe("0");
    for (const key of ["ArrowLeft", "Shift+Equal", "Minus"]) {
      const before = await draws();
      await scene.press(key);
      await expect.poll(draws).toBeGreaterThan(before);
    }

    const beforeRestore = await draws();
    await canvas.evaluate((element) => {
      const canvas = element as HTMLCanvasElement;
      const extension = canvas.getContext("webgl2")?.getExtension("WEBGL_lose_context");
      if (!extension) throw new Error("WEBGL_lose_context is unavailable");
      canvas.addEventListener("webglcontextlost", () => {
        setTimeout(() => extension.restoreContext(), 0);
      }, { once: true });
      extension.loseContext();
    });
    await expect.poll(draws).toBeGreaterThan(beforeRestore);
  });

  test("TestEmbeddings_RoutedArtPairsThemesWithTheSubmittedText", async ({ page }) => {
    let dimensions = 2;
    const requests: Array<{ model: string; input: string | string[] }> = [];
    await page.route("**/v1/embeddings", async (route) => {
      const request = route.request().postDataJSON();
      requests.push(request);
      const inputs = [request.input].flat();
      await route.fulfill({ json: {
        model: "shared-upstream-name",
        data: inputs.map((_, index) => ({
          index, embedding: Array.from({ length: dimensions }, (_, i) => i + 1),
        })).reverse(),
      } });
    });
    await page.goto("/browser-tests/embeddings.html");
    await page.evaluate(async (storePath) => {
      const { activeProfile, profiles } = await import(storePath);
      profiles.set([
        { id: "first", pins: { "test-embedding": "model-a" } },
        { id: "second", pins: { "test-embedding": "model-b" } },
      ]);
      activeProfile.set("first");
    }, "/src/stores/api.ts");

    const embed = page.getByRole("button", { name: "Embed", exact: true });
    const prompt = page.getByPlaceholder("Text to embed...");
    const scene = page.getByRole("application", { name: /Rotatable 3D bouquet/ });
    await prompt.fill("First text");
    await embed.click();
    await expect(page.getByText("2 dimensions", { exact: true })).toBeVisible();
    await expect(scene).toHaveAttribute("tabindex", "0");
    expect(requests).toHaveLength(1);
    expect(requests[0].model).toBe("test-embedding");
    expect(requests[0].input).toHaveLength(22);
    expect(requests[0].input[0]).toBe("First text");

    await page.evaluate(async (storePath) => {
      const { activeProfile } = await import(storePath);
      activeProfile.set("second");
    }, "/src/stores/api.ts");
    dimensions = 3;
    await page.getByRole("tab", { name: "Numbers" }).click();
    await prompt.fill("Second text");
    await embed.click();
    await expect(page.getByText("3 dimensions", { exact: true })).toBeVisible();
    expect(requests[1].input).toBe("Second text");

    await prompt.fill("Unsubmitted draft");
    await page.getByRole("tab", { name: "Visualization" }).click();
    await expect(scene).toHaveAttribute("tabindex", "0");
    expect(requests).toHaveLength(3);
    expect(requests[2].input).toHaveLength(22);
    expect(requests[2].input[0]).toBe("Second text");
  });
});
