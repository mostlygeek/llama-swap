import { expect, test, type Page } from "@playwright/test";

const gpus = [
  "GPU-11111111-1111-1111-1111-111111111111",
  "GPU-22222222-2222-2222-2222-222222222222",
  "GPU-33333333-3333-3333-3333-333333333333",
];

function fixture() {
  return {
    models: [
      { model: "m", mode: "auto", gpus: [], splitGPUs: [gpus[0], gpus[1]] },
      { model: "n", mode: "auto", gpus: [], splitGPUs: [] },
    ],
    gpus: gpus.map((uuid, index) => ({
      uuid, capacityBytes: 24 * 1024 ** 3,
      usedBytes: index === 0 ? 8 * 1024 ** 3 : 0,
      reservedBytes: 0,
      effectiveBytes: 16 * 1024 ** 3,
      loadPercent: index === 2 ? null : 40 + index,
      fresh: index === 0,
    })),
    instances: [{ model: "m", id: "m#replica", role: "replica", state: "ready", active: 0, slots: 2, gpus: [gpus[1]], draining: false }],
    requests: [{ id: "req-1", revision: 1, model: "m", client: "test-client", state: "pending", destination: "", reason: "capacity" }],
    moves: [],
  };
}

async function mockStatus(page: Page, read: () => ReturnType<typeof fixture>) {
  await page.route("**/api/placement", async (route) => {
    if (new URL(route.request().url()).pathname !== "/api/placement") return route.continue();
    await route.fulfill({ json: read() });
  });
}

test("placement controls disappear when the API is disabled", async ({ page }) => {
  await page.route("**/api/placement", (route) => route.fulfill({ status: 404, body: "not found" }));
  await page.goto("/browser-tests/manual-placement.html");
  await expect(page.getByRole("heading", { name: "GPU placement" })).toHaveCount(0);
  await expect(page.getByLabel("GPU destination for next Playground request")).toHaveCount(0);
});

test("empty placement state is explicit and unknown metrics stay unknown", async ({ page }) => {
  const empty = { models: [], gpus: [], instances: [], requests: [], moves: [] };
  await mockStatus(page, () => empty);
  await page.goto("/browser-tests/manual-placement.html");
  await expect(page.getByText("No GPU devices reported.")).toBeVisible();
  await expect(page.getByText("No configured local models are available for placement control.")).toBeVisible();
  await expect(page.getByRole("heading", { name: "Active and pending requests" })).toHaveCount(0);
});

test("policy, preview, move confirmation and cancellation call the control API", async ({ page }) => {
  let state = fixture();
  const calls: { method: string; path: string; body: Record<string, unknown> }[] = [];
  await mockStatus(page, () => state);
  await page.route("**/api/placement/**", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const body = request.postDataJSON?.() as Record<string, unknown> ?? {};
    calls.push({ method: request.method(), path: url.pathname, body });
    if (url.pathname === "/api/placement/policy") {
      state.models[0] = { ...state.models[0], mode: String(body.mode), gpus: body.gpus as string[] };
      return route.fulfill({ json: { applied: true } });
    }
    if (url.pathname === "/api/placement/move/preview") {
      return route.fulfill({ json: { planAction: "load", planReason: "direct_single", planDetail: "ready", activeRequests: 0, victims: [], claimBlocked: false } });
    }
    if (url.pathname === "/api/placement/move" && request.method() === "POST") {
      state.moves = [{ model: "m", gpus: body.gpus as string[], state: "pending" }];
      return route.fulfill({ status: 202 });
    }
    if (url.pathname === "/api/placement/move" && request.method() === "DELETE") {
      state.moves = [];
      return route.fulfill({ status: 204 });
    }
    return route.fulfill({ status: 404 });
  });

  await page.goto("/browser-tests/manual-placement.html");
  const policy = page.getByLabel("Desired policy for m");
  await policy.selectOption(`force|${gpus[0]}`);
  await expect.poll(() => state.models[0].mode).toBe("force");
  expect(calls.some((call) => call.path === "/api/placement/policy" && call.body.mode === "force")).toBeTruthy();

  await page.getByRole("button", { name: "Preview move" }).click();
  await expect(page.getByText("Plan: load · direct_single")).toBeVisible();
  await page.getByRole("button", { name: "Confirm move" }).click();
  await expect(page.getByRole("heading", { name: "Pending moves" })).toBeVisible();
  await page.getByRole("button", { name: "Cancel move" }).click();
  await expect(page.getByText("Pending moves")).toHaveCount(0);
  expect(calls.map((call) => `${call.method} ${call.path}`)).toEqual(expect.arrayContaining([
    "POST /api/placement/move/preview", "POST /api/placement/move", "DELETE /api/placement/move",
  ]));
});

test("queue policy sends the empty model-policy value shown by the selector", async ({ page }) => {
  const state = fixture();
  let submitted: Record<string, unknown> | undefined;
  await mockStatus(page, () => state);
  await page.route("**/api/placement/requests/**", async (route) => {
    submitted = route.request().postDataJSON() as Record<string, unknown>;
    await route.fulfill({ json: state.requests[0] });
  });
  await page.goto("/browser-tests/manual-placement.html");
  const select = page.getByLabel("New destination for req-1");
  await expect(select).toHaveValue("");
  await page.getByRole("button", { name: "Apply" }).click();
  await expect.poll(() => submitted).toMatchObject({ mode: "", gpus: [] });
});

test("failed policy update restores the value from server status", async ({ page }) => {
  const state = fixture();
  await mockStatus(page, () => state);
  await page.route("**/api/placement/policy", (route) => route.fulfill({ status: 500, body: "failed" }));
  await page.goto("/browser-tests/manual-placement.html");
  const select = page.getByLabel("Desired policy for m");
  await select.selectOption(`force|${gpus[0]}`);
  await expect(select).toHaveValue("auto");
});

test("policy changes discard the preview so an unpreviewed target cannot be confirmed", async ({ page }) => {
  const state = fixture();
  state.models[0] = { ...state.models[0], mode: "force", gpus: [gpus[0]] };
  let moves = 0;
  await mockStatus(page, () => state);
  await page.route("**/api/placement/**", async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === "/api/placement/move/preview") return route.fulfill({ json: { planAction: "load", victims: [] } });
    if (path === "/api/placement/policy") return route.fulfill({ json: { applied: true } });
    if (path === "/api/placement/move") moves++;
    return route.fulfill({ status: 202 });
  });
  await page.goto("/browser-tests/manual-placement.html");
  await page.getByRole("button", { name: "Preview move" }).click();
  await expect(page.getByRole("button", { name: "Confirm move" })).toBeVisible();
  await page.getByLabel("Desired policy for m").selectOption("auto");
  await expect(page.getByRole("button", { name: "Confirm move" })).toHaveCount(0);
  expect(moves).toBe(0);
});

test("pending reassignment reports stale 409 and refreshes the request", async ({ page }) => {
  let state = fixture();
  let reassignments = 0;
  await mockStatus(page, () => state);
  await page.route("**/api/placement/requests/**", async (route) => {
    reassignments++;
    if (reassignments === 1) {
      state.requests[0].revision = 2;
      return route.fulfill({ status: 200, json: state.requests[0] });
    }
    return route.fulfill({ status: 409, body: "stale placement request revision" });
  });
  await page.goto("/browser-tests/manual-placement.html");
  await page.getByLabel("New destination for req-1").selectOption(`force|${gpus[2]}`);
  await page.getByRole("button", { name: "Apply" }).click();
  await expect(page.getByText("req-1 · r2")).toBeVisible();
  await page.getByRole("button", { name: "Apply" }).click();
  await expect(page.getByRole("alert").filter({ hasText: "Placement changed while you were editing" })).toBeVisible();
  await expect.poll(() => reassignments).toBe(2);
});

test("Playground separates model policy and Auto, scopes overrides to one chat, and labels GPUs", async ({ page }) => {
  let denied = true;
  const state = fixture();
  await page.route("**/api/placement", async (route) => {
    if (new URL(route.request().url()).pathname !== "/api/placement") return route.continue();
    if (denied) return route.fulfill({ status: 403, body: "forbidden" });
    return route.fulfill({ json: state });
  });
  await page.goto("/browser-tests/manual-placement.html");
  await expect(page.getByRole("alert").filter({ hasText: "403: placement controls" }).first()).toBeVisible();
  denied = false;
  await page.reload();
  const gpuShort = `${gpus[0].slice(0, 8)}…${gpus[0].slice(-4)}`;
  const hardwareGPU = page.getByRole("heading", { name: `GPU 0 · ${gpuShort}` });
  await expect(hardwareGPU).toHaveAttribute("title", gpus[0]);
  const policyGPU = page.getByLabel("Desired policy for m").locator("option", { hasText: `Prefer GPU 0 · ${gpuShort}` });
  await expect(policyGPU).toHaveAttribute("title", gpus[0]);
  const override = page.getByLabel("GPU destination for next Playground request");
  await expect(override).toHaveValue("policy");

  let sentGPUHeader = "";
  await page.route("**/v1/chat/completions", async (route) => {
    sentGPUHeader = route.request().headers()["x-llama-swap-gpu"] ?? "";
    await route.fulfill({
      status: 200,
      headers: { "Content-Type": "text/event-stream", "X-Llama-Swap-Instance": "m#replica" },
      body: "data: [DONE]\n\n",
    });
  });
  await page.getByLabel("GPU destination for next Playground request").selectOption("instance");
  await page.getByLabel("Target model instance").selectOption("m#replica");
  await page.getByRole("button", { name: "Send test request" }).click();
  await expect.poll(() => sentGPUHeader).toBe("instance:m#replica");
  await expect(page.getByText("Served by: m#replica", { exact: false })).toBeVisible();

  await expect(override).toHaveValue("policy");
  await page.getByRole("button", { name: "Send test request" }).click();
  await expect.poll(() => sentGPUHeader).toBe("");

  await override.selectOption("auto");
  await page.getByRole("button", { name: "Send test request" }).click();
  await expect.poll(() => sentGPUHeader).toBe("auto");

  await override.selectOption("split");
  await page.getByRole("button", { name: "Send test request" }).click();
  await expect.poll(() => sentGPUHeader).toBe(`split:${gpus[0]},${gpus[1]}`);

  await override.selectOption("force");
  await page.getByLabel("Target GPU").selectOption(gpus[2]);
  await page.getByLabel("Playground model").selectOption("n");
  await expect(override).toHaveValue("policy");
  await page.getByRole("button", { name: "Send test request" }).click();
  await expect.poll(() => sentGPUHeader).toBe("");
  await override.selectOption("prefer");
  await expect(page.getByLabel("Target GPU").locator("option").nth(0)).toHaveText(`GPU 0 · ${gpuShort}`);
  await expect(page.getByLabel("Target GPU").locator("option").nth(0)).toHaveAttribute("title", gpus[0]);
});
