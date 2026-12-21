import { describe, expect, it } from "vitest";
import { estimateFieldErrors, reserveDescription } from "./estimateSettings";
import { ManagerStore } from "./managerStore.svelte";

const template = { name: "p40", group: "", defaultCtx: 8192, maxCtx: 262144, kvTypes: ["q8_0", "f16"] };

describe("estimate settings", () => {
  it("does not report valid fields when automatic context is pending without GGUF files", () => {
    const store = new ManagerStore();
    store.status = { dirs: [], templates: [template], allowedFlags: [], vramGiB: 48, ramGiB: 64, running: [], busy: false, freeMarginPercent: 0 };
    store.template = "p40";
    store.repo = { repo: "Qwen/Qwen4-35B-A3B", sha: "x", quants: [] };
    store.ctx = 262144;
    store.kv = "q8_0";
    store.policy = "balanced";
    store.reserve = 5;
    store.contextAutomatic = true;
    store.autoContextPending = true;
    expect(store.invalid).toBe(true);
    expect(estimateFieldErrors(template, store.ctx, store.kv, store.policy, store.reserve)).toEqual([]);
  });
  it("names each invalid field", () => {
    expect(estimateFieldErrors(template, 256, "bad", "balanced", -1)).toEqual([
      expect.stringContaining("Context"), expect.stringContaining("KV cache"), expect.stringContaining("VRAM reserve"),
    ]);
  });
  it("shows the effective balanced reserve", () => {
    expect(reserveDescription("balanced", 5)).toContain("5% selected → 15% applied");
    expect(reserveDescription("balanced", 20)).toContain("20% applied");
    expect(reserveDescription("gpu", 5)).not.toContain("15%");
  });
});
