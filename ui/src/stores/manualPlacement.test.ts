import { afterEach, describe, expect, it, vi } from "vitest";
import {
  fetchManualPlacement,
  PlacementAPIError,
  putPlacementPolicy,
  reassignPlacementRequest,
} from "./manualPlacement";

afterEach(() => vi.unstubAllGlobals());

describe("manual placement API", () => {
  it("treats a disabled placement API as unavailable", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("disabled", { status: 404 })));
    await expect(fetchManualPlacement()).resolves.toBeNull();
  });

  it("sends model policy and stable queued-request revisions", async () => {
    const fetch = vi.fn()
      .mockResolvedValueOnce(new Response("{}", { status: 200 }))
      .mockResolvedValueOnce(new Response("{}", { status: 200 }));
    vi.stubGlobal("fetch", fetch);
    await putPlacementPolicy("m", "force", ["GPU-a"]);
    await reassignPlacementRequest("r/1", 4, "m", "prefer", ["GPU-b"]);
    expect(fetch.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      ["/api/placement/policy", "PUT", JSON.stringify({ model: "m", mode: "force", gpus: ["GPU-a"] })],
      ["/api/placement/requests/r%2F1", "POST", JSON.stringify({ revision: 4, model: "m", mode: "prefer", gpus: ["GPU-b"] })],
    ]);
  });

  it("preserves conflict status for a visible 409 message", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("stale", { status: 409 })));
    await expect(putPlacementPolicy("m", "auto", [])).rejects.toMatchObject({
      name: "PlacementAPIError",
      status: 409,
      message: "Placement changed while you were editing. The latest status has been refreshed.",
    } satisfies Partial<PlacementAPIError>);
  });
});
