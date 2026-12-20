import { expect, test } from "@playwright/test";

test("registration keeps an explicitly selected GPU", async ({ page }) => {
  let body: Record<string, unknown> | undefined;
  await page.route("**/api/manager/register/preview", async (route) => {
    body = route.request().postDataJSON();
    await route.fulfill({ json: {
      name: "q35", diff: "+model q35 on GPU-1", configSha: "cfg", planSha: "plan",
      gpuModels: [{id:"q35",uuid:"GPU-1",pool:"gpu1",capacityMiB:12000,fits:true}],
    }});
  });
  await page.goto("/browser-tests/gpu-register.html");
  await page.locator("select").first().selectOption("GPU-1");
  await expect(page.getByLabel("Capacity pool for GPU 1")).toHaveValue("gpu1");
  await page.getByLabel("Capacity pool for GPU 1").selectOption("gpu1");
  await page.getByLabel("Capacity pool unit if the total is ambiguous").selectOption("GiB");
  await page.getByRole("button", { name: "Validate and preview" }).click();
  await expect(page.getByRole("heading", { name: "GPU assignment preview" })).toBeVisible();
  expect(body?.gpu).toBe("GPU-1");
  expect(body?.gpuPools).toEqual({"GPU-1":"gpu1"});
  expect(body?.gpuPoolUnits).toEqual({"GPU-1":"GiB"});
});
