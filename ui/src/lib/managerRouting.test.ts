import { describe, expect, it } from "vitest";
import {
  addGroup,
  groupSpecs,
  modelsDirty,
  modelsError,
  modelsPayload,
  removeGroup,
  restoreRoutingPart,
  routerDirty,
  routerError,
  routerPayload,
  routingDraft,
  type ModelCapacity,
  type RoutingResponse,
} from "./managerRouting";

const model = (id: string, group: string, over: Partial<ModelCapacity> = {}): ModelCapacity => ({
  id,
  group,
  vramMiB: 1000,
  ramMiB: 800,
  cpuMiB: 0,
  current: null,
  ttl: -1,
  ctx: 8192,
  kvType: "q8_0",
  estimated: true,
  ...over,
});
const response: RoutingResponse = {
  configSha: "s",
  use: "group",
  pools: null,
  proposedPools: { vram: 24576, ram: 10240 },
  globalTTL: 0,
  models: [
    model("big", "g", { vramMiB: 21000, ttl: 600 }),
    model("embed", "e"),
    model("img", "g", { estimated: false, note: "not a llama-server GGUF model" }),
  ],
  groups: {
    e: { swap: true, exclusive: true, persistent: false, members: ["embed"] },
    g: { swap: true, exclusive: true, persistent: false, members: ["img", "big"] },
  },
};

describe("managerRouting", () => {
  it("opens capacity when the API returns a null model list", () => {
    const draft = routingDraft({ ...response, use: "capacity", groups: null, models: null });
    expect(draft).toMatchObject({ use: "capacity", rows: [], groups: [], usesRam: false });
  });

  it("takes estimates, the whole GPU for unknown models, and the file's ttl", () => {
    const d = routingDraft(response);
    expect(d.rows.map((r) => [r.id, r.vram, r.ttl])).toEqual([
      ["big", 21000, 600],
      ["embed", 1000, null],
      ["img", 24576, null],
    ]);
    expect(d.usesRam).toBe(false);
    expect(routingDraft({ ...response, models: [model("x", "", { cpuMiB: 5 })] }).usesRam).toBe(true);
  });

  it("saves models and router separately", () => {
    const saved = routingDraft(response);
    const d = routingDraft(response);
    d.rows[1].ttl = 1800;
    expect(modelsDirty(d, saved)).toBe(true);
    expect(routerDirty(d, saved)).toBe(false);
    expect(modelsPayload(d, "s", saved)).toEqual({ configSha: "s", ttls: { embed: 1800 } });
    d.rows[0].ttl = null;
    expect(modelsPayload(d, "s", saved).ttls).toEqual({ big: -1, embed: 1800 });

    expect(routerPayload(d, "s")).toEqual({ configSha: "s", use: "group", pools: {}, models: {} });
    d.use = "capacity";
    expect(routerDirty(d, saved)).toBe(true);
    expect(routerPayload(d, "s")).toEqual({
      configSha: "s",
      use: "capacity",
      pools: { vram: 24576 },
      models: { big: { vram: 21000 }, embed: { vram: 1000 }, img: { vram: 24576 } },
    });
  });

  it("edits groups and keeps member order", () => {
    const saved = routingDraft(response);
    const d = routingDraft(response);
    addGroup(d, "small");
    d.rows.find((r) => r.id === "embed")!.group = "small";
    expect(groupSpecs(d)).toEqual({
      e: { swap: true, exclusive: true, persistent: false, members: [] },
      g: { swap: true, exclusive: true, persistent: false, members: ["img", "big"] },
      small: { swap: true, exclusive: true, persistent: false, members: ["embed"] },
    });
    expect(modelsPayload(d, "s", saved).groups).toEqual(groupSpecs(d));
    removeGroup(d, "g");
    expect(d.rows.filter((r) => r.group === "")).toHaveLength(2);
    d.groups.push({ ...d.groups[0] });
    expect(modelsError(d)).toBe("Each group needs a unique name.");
  });

  it("validates ttl and capacity sizes", () => {
    const d = routingDraft(response);
    d.rows[0].ttl = 1.5;
    expect(modelsError(d)).toMatch(/Idle unload for big/);
    d.use = "capacity";
    d.rows[2].vram = 30000;
    expect(routerError(d)).toMatch(/img needs more VRAM/);
  });
});


it("discards one routing card by model ID without mutating the saved groups", () => {
  const saved = routingDraft(response);
  const draft = routingDraft(response);
  draft.rows.reverse();
  draft.rows[0].vram = 123;
  draft.rows[0].group = "e";
  draft.rows[2].ttl = 20;
  draft.use = "capacity";
  restoreRoutingPart(draft, saved, "models");
  expect(draft.rows[0]).toMatchObject({ group: "g", vram: 123 });
  expect(draft.rows[2].ttl).toBe(600);
  draft.groups[0].members.push("other");
  expect(saved.groups[0].members).toEqual(["embed"]);
  draft.rows[2].ttl = 25;
  restoreRoutingPart(draft, saved, "router");
  expect(draft.rows[2].ttl).toBe(25);
  expect(draft.rows[0].vram).toBe(24576);
  expect(draft.use).toBe("group");
});

it("retains manual RAM even without CPU offload", () => {
  const d = routingDraft({ ...response, use: "capacity", pools: { ram: 32768 },
    models: [model("manual", "", { estimated: false, current: { vram: 123, ram: 456 } })] });
  const result = routerPayload(d, "config");
  expect(result.pools).toMatchObject({ ram: 32768 });
  expect(result.models).toMatchObject({ manual: { ram: 456 } });
});

it("keeps placement separate from shared pools and flags the group switch", () => {
  const placement = { gpus: [{ uuid: "GPU-1", capacityMiB: 24000, capacityAuto: true, marginMiB: 1000, externalMiB: 500 }] };
  const d = routingDraft({ ...response, use: "capacity", placement, models: [model("m", "", { placementSingleMiB: 12000 })] });
  expect(d.rows[0].placementSingleMiB).toBe(12000);
  expect(d.placement?.gpus[0].capacityAuto).toBe(true);
  expect(routerPayload(d, "s")).toEqual({ configSha: "s", use: "capacity" });
  d.use = "group";
  expect(routerPayload(d, "s")).toEqual({ configSha: "s", use: "group", pools: {}, models: {}, confirmPlacementExit: true });
});

it("reports a local group assignment whose group was removed by another save", async () => {
  const { mergeRouting } = await import("./managerDraft");
  const saved = routingDraft(response);
  const local = routingDraft(response);
  local.rows.find((r) => r.id === "embed")!.group = "g";
  const latest = routingDraft({ ...response, groups: { e: response.groups!.e } });
  expect(() => mergeRouting(saved, local, latest, "router")).toThrow("Group g was removed");
  const kept = routingDraft(response);
  expect(mergeRouting(saved, local, kept, "router").rows.find((r) => r.id === "embed")!.group).toBe("g");
});
