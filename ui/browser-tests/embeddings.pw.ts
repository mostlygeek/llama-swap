import { expect, test } from "@playwright/test";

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
      json: { data: [{ index: 0, embedding: [0.1, 0.2] }], usage: { total_tokens: 4 } },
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
});
