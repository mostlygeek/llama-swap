import { expect, test, type Locator } from "@playwright/test";

const gpu0 = "GPU-11111111-1111-1111-1111-111111111111";
const gpu1 = "GPU-22222222-2222-2222-2222-222222222222";

async function expectNoHorizontalOverflow(fieldset: Locator) {
  await expect(fieldset).toBeVisible();
  const box = await fieldset.evaluate((element) => {
    const rect = element.getBoundingClientRect();
    const children = Array.from(element.querySelectorAll("input, select")).map((child) => child.getBoundingClientRect());
    return {
      scrollWidth: element.scrollWidth,
      clientWidth: element.clientWidth,
      left: rect.left,
      right: rect.right,
      childRight: Math.max(rect.left, ...children.map((child) => child.right)),
      viewport: window.innerWidth,
    };
  });
  expect(box.scrollWidth).toBeLessThanOrEqual(box.clientWidth + 1);
  expect(box.left).toBeGreaterThanOrEqual(0);
  expect(box.right).toBeLessThanOrEqual(box.viewport + 1);
  expect(box.childRight).toBeLessThanOrEqual(box.right + 1);
}

test.describe("desktop", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test("placement fields fit and keep full GPU identities", async ({ page }) => {
    await page.goto("/browser-tests/model-placement.html");
    const fieldset = page.getByRole("group", { name: "GPU placement" });
    await expectNoHorizontalOverflow(fieldset);
    await expect(fieldset.getByText(`GPU ${gpu0}`)).toBeVisible();
    await expect(fieldset.getByLabel(/Single-GPU memory/)).toHaveAttribute("type", "text");
  });
});

test.describe("mobile 390px", () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

  test("placement fields fit without horizontal overflow", async ({ page }) => {
    await page.goto("/browser-tests/model-placement.html");
    await expectNoHorizontalOverflow(page.getByRole("group", { name: "GPU placement" }));
  });
});

test("edits and review keep placement values as strings", async ({ page }) => {
  await page.goto("/browser-tests/model-placement.html");
  const fieldset = page.getByRole("group", { name: "GPU placement" });
  const single = fieldset.getByLabel(/Single-GPU memory/);
  const replicas = fieldset.getByLabel(/Simultaneous copies/);
  const protection = fieldset.getByLabel(/Eviction protection/);
  const splits = [gpu0, gpu1].map((gpu) => fieldset.locator("label").filter({ hasText: gpu }).locator("input"));

  await single.fill("8192");
  await replicas.selectOption({ label: "Up to two copies" });
  await protection.selectOption({ label: "Protected" });
  await fieldset.getByLabel("Default GPU policy").selectOption("prefer");
  await fieldset.getByLabel("Policy GPU UUIDs (comma-separated)").fill(gpu0);
  for (const split of splits) await split.fill("0");

  expect(await single.inputValue()).toBe("8192");
  for (const split of splits) expect(await split.inputValue()).toBe("0");

  await page.getByRole("button", { name: /Review changes/ }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText("Review changes")).toBeVisible();
  await expect(dialog.getByText("8,192 MiB", { exact: true })).toBeVisible();
  await expect(dialog.getByText("Up to two copies")).toBeVisible();
  await expect(dialog.getByText("Protected", { exact: true })).toBeVisible();
  await expect(dialog.getByText(`GPU ${gpu0}`)).toBeVisible();

  const changes = JSON.parse((await page.getByTestId("changes").textContent()) ?? "{}");
  expect(changes["placement.singleMiB"]).toBe("8192");
  expect(changes["placement.maxReplicas"]).toBe("2");
  expect(changes["placement.protected"]).toBe("true");
  expect(changes["placement.policy.mode"]).toBe("prefer");
  expect(changes["placement.policy.gpus"]).toBe(gpu0);
  expect(changes[`placement.splitMiB.${gpu0}`]).toBe("0");
  expect(changes[`placement.splitMiB.${gpu1}`]).toBe("0");
});

test("legacy models hide GPU placement fields", async ({ page }) => {
  await page.goto("/browser-tests/model-placement.html?legacy=1");
  await expect(page.getByRole("group", { name: "GPU placement" })).toHaveCount(0);
  await expect(page.getByText("Idle timeout (seconds)")).toBeVisible();
});
