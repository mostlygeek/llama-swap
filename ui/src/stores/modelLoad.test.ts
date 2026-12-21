import { describe, expect, it } from "vitest";
import { loadingMessage, loadingPercent, queuedModelStatus } from "./modelLoad";
import type { ManualPlacementStatus, Model } from "../lib/types";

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

describe("queuedModelStatus", () => {
  const waiting = model({ id: "second", state: "stopped" });
  const loading = model({ id: "first", state: "starting" });
  const basePlacement: ManualPlacementStatus = {
    models: [],
    gpus: [],
    moves: [],
    instances: [
      { model: "first", id: "first", role: "primary", state: "loading", active: 0, slots: 1, gpus: ["GPU-0"], draining: false },
    ],
    requests: [{ id: "r1", revision: 1, model: "second", state: "pending" }],
  };

  it("shows a queued request waiting for the model currently loading", () => {
    expect(queuedModelStatus(waiting, [loading, waiting], basePlacement)).toEqual({
      waitingFor: "first",
      label: "queued (waiting for first to load)",
    });
  });

  it("uses the live starting model when placement has not reported its loading instance yet", () => {
    const placement = { ...basePlacement, instances: [] };
    expect(queuedModelStatus(waiting, [loading, waiting], placement)).toMatchObject({ waitingFor: "first" });
  });

  it("drops the queued label as soon as the model starts loading", () => {
    const starting = model({ id: "second", state: "starting" });
    expect(queuedModelStatus(starting, [loading, starting], basePlacement)).toBeUndefined();
  });

  it("only treats pending placement requests as queued", () => {
    const active = { ...basePlacement, requests: [{ ...basePlacement.requests[0], state: "active" }] };
    expect(queuedModelStatus(waiting, [loading, waiting], active)).toBeUndefined();
    expect(queuedModelStatus(waiting, [loading, waiting], null)).toBeUndefined();
  });

  it("matches queued requests through model aliases", () => {
    const aliased = model({ id: "second", aliases: ["second-alias"], state: "stopped" });
    const placement = { ...basePlacement, requests: [{ ...basePlacement.requests[0], model: "second-alias" }] };
    expect(queuedModelStatus(aliased, [loading, aliased], placement)).toMatchObject({ waitingFor: "first" });
  });

  it("labels a queued request even when no blocker is known yet", () => {
    const placement = { ...basePlacement, instances: [], requests: [{ ...basePlacement.requests[0] }] };
    expect(queuedModelStatus(waiting, [waiting], placement)).toEqual({ waitingFor: undefined, label: "queued" });
  });
});
