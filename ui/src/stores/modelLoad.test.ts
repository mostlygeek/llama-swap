import { afterEach, describe, expect, it, vi } from "vitest";
import { models } from "./api";
import { cancelLoad, handleLoadModel, isPending, loadingMessage, loadingPercent } from "./modelLoad";
import type { Model } from "../lib/types";

function model(fields: Partial<Model>): Model {
  return { id: "m", state: "stopped", name: "", description: "", unlisted: false, peerID: "", ...fields };
}

describe("loadingPercent", () => {
  it("rounds the reported fraction down to a whole percentage", () => {
    expect(loadingPercent(model({ state: "starting", loadingProgress: 0.426 }))).toBe(42);
    expect(loadingPercent(model({ state: "starting", loadingProgress: 0 }))).toBe(0);
    // kyojin caps progress at 0.999 until it is ready
    expect(loadingPercent(model({ state: "starting", loadingProgress: 0.999 }))).toBe(99);
  });

  it("is undefined without progress or once the model is no longer starting", () => {
    expect(loadingPercent(model({ state: "starting" }))).toBeUndefined();
    expect(loadingPercent(model({ state: "ready", loadingProgress: 1 }))).toBeUndefined();
    expect(loadingPercent(undefined)).toBeUndefined();
  });
});

describe("loadingMessage", () => {
  it("is only shown while starting", () => {
    expect(loadingMessage(model({ state: "starting", loadingMessage: "loading tensors" }))).toBe("loading tensors");
    expect(loadingMessage(model({ state: "ready", loadingMessage: "loading tensors" }))).toBe("");
    expect(loadingMessage(model({ state: "starting" }))).toBe("");
  });
});

describe("manual model load", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    models.set([]);
  });

  it("releases an unanswered index request once its model becomes ready", async () => {
    let signal!: AbortSignal;
    vi.stubGlobal("fetch", vi.fn((_path: string, init: RequestInit) => {
      signal = init.signal!;
      return new Promise<Response>((_, reject) => {
        signal.addEventListener("abort", () => reject(signal.reason), { once: true });
      });
    }));

    models.set([model({ state: "stopped" })]);
    const load = handleLoadModel("m");
    try {
      await handleLoadModel("m");
      expect(fetch).toHaveBeenCalledOnce();
      models.set([model({ state: "starting" }), model({ id: "other", state: "ready" })]);
      expect(signal.aborted).toBe(false);
      expect(isPending("m")).toBe(true);
      models.set([model({ state: "ready" })]);
      expect(signal.aborted).toBe(true);
    } finally {
      cancelLoad("m");
      await load;
    }
    expect(isPending("m")).toBe(false);
  });

  it("does not cancel from the cached snapshot or keep listening after completion", async () => {
    let signal!: AbortSignal;
    vi.stubGlobal("fetch", vi.fn((_path: string, init: RequestInit) => {
      signal = init.signal!;
      return Promise.resolve(new Response());
    }));

    models.set([model({ state: "ready" })]);
    await handleLoadModel("m");
    models.set([model({ state: "stopped" })]);
    models.set([model({ state: "ready" })]);
    expect(signal.aborted).toBe(false);
    expect(isPending("m")).toBe(false);
  });
});
