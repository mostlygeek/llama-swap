import { expect, test } from "@playwright/test";

test("registration preview gathers explicit pool mapping for each GPU", async ({ page }) => {
  let body: Record<string, unknown> | undefined;
  await page.route("**/api/manager/register/preview", async (route) => {
    body = route.request().postDataJSON();
    await route.fulfill({ json: {
      name: "q35", diff: "+selector q35 -> q35-g0,q35-g1", configSha: "cfg", planSha: "plan",
      gpuModels: [
        {id:"q35-g0",uuid:"GPU-0",pool:"gpu0",capacityMiB:12000,fits:true},
        {id:"q35-g1",uuid:"GPU-1",pool:"gpu1",capacityMiB:12000,fits:false},
      ],
    }});
  });
  await page.goto("/browser-tests/gpu-register.html");
  await page.locator("select").first().selectOption("auto");
  await expect(page.getByLabel("Capacity pool for GPU 0")).toBeVisible();
  await page.getByLabel("Capacity pool for GPU 0").selectOption("gpu0");
  await page.getByLabel("Capacity pool for GPU 1").selectOption("gpu1");
  await page.getByRole("button", { name: "Validate and preview" }).click();
  await expect(page.getByRole("heading", { name: "GPU set preview" })).toBeVisible();
  await expect(page.getByText("This copy is estimated to exceed this GPU's VRAM.")).toBeVisible();
  expect(body?.gpu).toBe("auto");
  expect(body?.gpuPools).toEqual({"GPU-0":"gpu0","GPU-1":"gpu1"});
});

test("registration explains single-GPU and non-capacity limitations", async ({ page }) => {
  await page.goto("/browser-tests/gpu-register.html?one");
  await page.locator("select").first().selectOption("auto");
  await expect(page.getByText("Only one GPU with a stable UUID was detected.")).toBeVisible();
  await page.goto("/browser-tests/gpu-register.html?group");
  const automatic = page.locator("select").first().locator("option[value=auto]");
  await expect(automatic).toBeDisabled();
  await expect(page.getByText("Automatic GPU sets require router capacity.")).toBeVisible();
});
