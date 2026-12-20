import { createServer, type ServerResponse } from "node:http";
import { mkdir } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { expect, test } from "@playwright/test";

test("load test distinguishes queued, loading, and writing requests", async ({ page }) => {
  test.setTimeout(10000);
  const held: ServerResponse[] = [];
  const openResponses = new Set<ServerResponse>();
  let allowedOrigin = "";
  let placementCalls = 0;
  const upstream = createServer((request, response) => {
    openResponses.add(response);
    response.on("close", () => openResponses.delete(response));
    response.setHeader("Access-Control-Allow-Origin", allowedOrigin);
    response.setHeader("Access-Control-Allow-Methods", "POST, OPTIONS");
    response.setHeader("Access-Control-Allow-Headers", "content-type, authorization");
    if (request.method === "OPTIONS") { response.writeHead(204).end(); return; }
    let body = "";
    request.setEncoding("utf8");
    request.on("data", (part) => { body += part; });
    request.on("end", () => {
      const model = JSON.parse(body).model;
      if (model === "writing-model") {
        response.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
        response.write('data: {"choices":[{"delta":{"content":"writing now"}}]}\n\n');
      } else {
        held.push(response);
      }
    });
  });
  await new Promise<void>((done) => upstream.listen(0, "127.0.0.1", done));
  const address = upstream.address();
  if (!address || typeof address === "string") throw new Error("local mock server did not start");

  try {
    await page.addInitScript(() => localStorage.clear());
    await page.goto("/browser-tests/load-test-status.html");
    allowedOrigin = new URL(page.url()).origin;
    await page.route("**/api/placement", (route) => { placementCalls++; return route.fulfill({ json: {
      models: [], gpus: [{ uuid: "GPU-test" }], moves: [],
      instances: [{ model: "loading-model", id: "instance-1", role: "primary", state: "loading", active: 0, slots: 1, gpus: ["GPU-test"], draining: false }],
      requests: [
        { id: "request-q", revision: 1, model: "queued-model", state: "pending" },
        { id: "request-l", revision: 1, model: "loading-model", state: "pending", destination: "GPU-test" },
        { id: "request-w", revision: 1, model: "writing-model", state: "active", destination: "GPU-test" },
      ],
    } }); });
    await page.route("**/v1/chat/completions", (route) => route.continue({ url: `http://127.0.0.1:${address.port}/v1/chat/completions` }));
    for (const model of ["queued-model", "loading-model", "writing-model"]) {
      await page.getByRole("button", { name: model, exact: true }).click();
    }
    void page.getByRole("button", { name: "Go" }).click().catch(() => undefined);
    await expect.poll(() => placementCalls).toBeGreaterThan(0);
    await expect(page.locator("span.status").filter({ hasText: /^queued$/ }), "queued status").toHaveCount(1, { timeout: 5000 });
    await expect(page.locator("span.status").filter({ hasText: /^loading$/ })).toHaveCount(1);
    await expect(page.locator("span.status").filter({ hasText: /^writing$/ })).toHaveCount(1);
    await expect(page.getByText("GPU0", { exact: true })).toBeVisible();
    const captureDir = fileURLToPath(new URL("../../handoff/capturas/", import.meta.url));
    await mkdir(captureDir, { recursive: true });
    await page.screenshot({ path: new URL("../../handoff/capturas/load-test-queued-loading-writing.png", import.meta.url).pathname, fullPage: true });
  } finally {
    for (const response of openResponses) response.end("data: [DONE]\n\n");
    await new Promise<void>((done) => upstream.close(() => done()));
  }
});
