import { expect, test } from "@playwright/test";

test("registration keeps an explicitly selected GPU", async ({ page }) => {
  let body: Record<string, unknown> | undefined;
  await page.route("**/api/manager/register/context", async (route) => {
    await route.fulfill({ json: { name: "q35", ctx: 32768, ctxPerSlot: 32768, sequences: 1, estimate: { fit: "ok", vramGiB: 12, ramGiB: 1 } } });
  });
  await page.route("**/api/manager/register/preview", async (route) => {
    body = route.request().postDataJSON();
    await route.fulfill({ json: {
      name: "q35", diff: "+model q35 on GPU-1", configSha: "cfg", planSha: "plan", ctx:32768, ctxPerSlot:32768, sequences:1,
      gpuModels: [{id:"q35",uuid:"GPU-1",pool:"gpu1",capacityMiB:12000,fits:true}],
    }});
  });
  await page.goto("/browser-tests/gpu-register.html");
  await page.locator("select").first().selectOption("GPU-1");
  await expect(page.getByLabel("Capacity pool for GPU 1")).toHaveCount(0);
  await page.getByRole("button", { name: "Validate and preview" }).click();
  await expect(page.getByRole("heading", { name: "GPU assignment preview" })).toBeVisible();
  expect(body?.gpu).toBe("GPU-1");
  expect(body?.gpuPools).toEqual({});
});

test("registration asks for a pool only when the GPU mapping is ambiguous", async ({ page }) => {
  await page.route("**/api/manager/register/context", async (route) => {
    await route.fulfill({ json: { name: "q35", ctx: 32768, ctxPerSlot: 32768, sequences: 1 } });
  });
  await page.goto("/browser-tests/gpu-register.html?ambiguous");
  await page.locator("select").first().selectOption("GPU-1");
  await expect(page.getByLabel("Capacity pool for GPU 1")).toBeVisible();
});

test("registration sends reasoning aliases as one shared model", async ({ page }) => {
  let body: Record<string, unknown> | undefined;
  await page.route("**/api/manager/register/context", async (route) => {
    await route.fulfill({ json: { name: "q35", ctx: 32768, ctxPerSlot: 32768, sequences: 1 } });
  });
  await page.route("**/api/manager/register/preview", async (route) => {
    body = route.request().postDataJSON();
    await route.fulfill({ json: { name: "q35", diff: "+aliases", configSha: "cfg", planSha: "plan", ctx: 32768, ctxPerSlot: 32768, sequences: 1 } });
  });
  await page.goto("/browser-tests/gpu-register.html?one");
  await page.getByLabel("Additional names (comma-separated)").fill("q35-no-thinking");
  await page.getByLabel("Names with reasoning off").fill("q35-no-thinking");
  await page.getByRole("button", { name: "Validate and preview" }).click();
  await expect(page.getByRole("heading", { name: "Review registration" })).toBeVisible();
  expect(body?.aliases).toEqual(["q35-no-thinking"]);
  expect(body?.reasoningOffAliases).toEqual(["q35-no-thinking"]);
});

test("placement registration offers one unpinned Fulcro entry", async ({ page }) => {
  await page.route("**/api/manager/register/context", async (route) => {
    await route.fulfill({ json: { name: "q35", ctx: 32768, ctxPerSlot: 32768, sequences: 1 } });
  });
  await page.goto("/browser-tests/gpu-register.html?placement");
  await expect(page.getByText(/Automatic \(Fulcro\)/)).toBeVisible();
  await expect(page.getByRole("combobox", { name: "GPU" })).toHaveCount(0);
});

test("advanced settings are folded and KV changes recalculate automatic context", async ({ page }) => {
  const kvValues: string[] = [];
  await page.route("**/api/manager/register/context", async (route) => {
    kvValues.push(route.request().postDataJSON().kvType);
    await route.fulfill({ json: { name: "q35", ctx: 32768, ctxPerSlot: 32768, sequences: 1 } });
  });
  await page.goto("/browser-tests/gpu-register.html?one");
  await expect(page.getByText("Advanced settings")).toBeVisible();
  await expect(page.getByLabel("KV cache")).toBeHidden();
  await page.getByText("Advanced settings").click();
  await expect(page.getByLabel("KV cache")).toBeVisible();
  await page.getByLabel("KV cache").selectOption("f16");
  await expect.poll(() => kvValues.some((value) => value === "f16")).toBe(true);
  await expect(page.getByLabel("Vision projector")).toHaveCount(0);
});
