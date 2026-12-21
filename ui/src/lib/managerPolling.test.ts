import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { SettingsStore } from "./managerSettingsStore.svelte";
import { ManagerStore } from "./managerStore.svelte";

const task = { id: "1", state: "running", kind: "download", title: "Test" };

function setup(tasks: () => Promise<object[]>) {
  const calls: string[] = [];
  vi.stubGlobal("fetch", async (path: string) => {
    const route = path.split("/").at(-1)!;
    calls.push(route);
    return Response.json(route === "tasks" ? await tasks() : route === "local" ? [] : {});
  });
  vi.stubGlobal("sessionStorage", { setItem: vi.fn(), removeItem: vi.fn() });
  return { store: new ManagerStore(), calls };
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("does not schedule idle polls and reuses the terminal task list", async () => {
  let list: object[] = [];
  const { store, calls } = setup(async () => list);
  await store.connect("test");
  expect(vi.getTimerCount()).toBe(0);
  list = [task];
  await store.update();
  calls.length = 0;
  await vi.advanceTimersByTimeAsync(1000);
  expect(calls).toEqual(["tasks"]);
  list = [{ ...task, state: "done" }];
  await vi.advanceTimersByTimeAsync(5000);
  expect(calls).toEqual(["tasks", "tasks", "status", "local", "orphans"]);
  expect(vi.getTimerCount()).toBe(0);
});

it("does not overlap slow polls or revive a locked session", async () => {
  let finish!: (value: object[]) => void;
  let count = 0;
  const { store } = setup(async () => ++count === 1 ? [task] : new Promise((resolve) => (finish = resolve)));
  await store.connect("test");
  await vi.advanceTimersByTimeAsync(5000);
  expect(count).toBe(2);
  store.lock();
  finish([task]);
  await vi.advanceTimersByTimeAsync(5000);
  expect(store.tasks).toEqual([]);
  expect(vi.getTimerCount()).toBe(0);
});

it("polls a queued settings save until completion and refreshes the cards once", async () => {
  const calls: string[] = [];
  const save = { ...task, kind: "routing", state: "queued" };
  vi.stubGlobal("sessionStorage", { setItem: vi.fn() });
  vi.stubGlobal("fetch", async (path: string, init: RequestInit) => {
    const route = path.split("/").at(-1)!;
    calls.push(route);
    if (init.method === "POST") return Response.json(save);
    if (route === "tasks") return Response.json([{ ...save, state: "done" }]);
    if (route === "settings") return Response.json({ settings: {} });
    return Response.json({ use: "group", models: [], proposedPools: { vram: 1024, ram: 1024 } });
  });
  const store = new SettingsStore();
  await store.connect("test");
  expect(vi.getTimerCount()).toBe(0);
  store.routingDraft!.use = "capacity";
  store.routingDraft!.groups.push({ name: "pending", swap: true, exclusive: false, persistent: false, members: [] });
  store.draft!.vramGiB = 24;
  calls.length = 0;
  await store.savePart("router");
  await vi.advanceTimersByTimeAsync(4000);
  expect(calls).toEqual(["routing", "tasks", "settings", "routing?suggest=gpu", "storage", "leftovers"]);
  expect(store.notice).toBe("Router saved.");
  expect(store.routingDraft!.groups[0].name).toBe("pending");
  expect(store.draft!.vramGiB).toBe(24);
  expect(vi.getTimerCount()).toBe(0);
});

it("clears the polling error once polling recovers", async () => {
  let fail = false;
  const { store } = setup(async () => {
    if (fail) throw new Error("network down");
    return [task];
  });
  await store.connect("test");
  await store.update();
  fail = true;
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.error).not.toBe("");
  fail = false;
  await vi.advanceTimersByTimeAsync(1000);
  expect(store.error).toBe("");
});

it("polls placement runtime without replacing the routing draft", async () => {
  const calls: string[] = [];
  let memoryFresh = true;
  vi.stubGlobal("sessionStorage", { setItem: vi.fn(), removeItem: vi.fn() });
  vi.stubGlobal("fetch", async (path: string) => {
    const route = path.split("/").at(-1)!;
    calls.push(route);
    if (route === "settings") return Response.json({ configSha: "same", settings: {} });
    if (route === "routing?suggest=gpu") {
      return Response.json({
        configSha: "same",
        use: "capacity",
        pools: { vram: 24, ram: 24 },
        proposedPools: { vram: 24, ram: 24 },
        groups: { g: { swap: true, exclusive: false, persistent: false, members: [] } },
        placement: { gpus: [{ uuid: "GPU-1", capacityMiB: 24000, marginMiB: 0, externalMiB: 0 }] },
        placementRuntime: { gpus: [{ uuid: "GPU-1", memoryFresh }] },
      });
    }
    if (route === "storage") return Response.json({ devices: [] });
    if (route === "leftovers") return Response.json({ items: [] });
    return Response.json({});
  });
  const store = new SettingsStore();
  await store.connect("test");
  store.routingDraft!.groups[0].name = "unsaved draft";
  store.routingDraft!.use = "group";
  const draft = store.routingDraft;
  calls.length = 0;
  memoryFresh = false;
  const stop = store.startPlacementRuntimePolling();
  await vi.advanceTimersByTimeAsync(0);
  expect(calls).toEqual(["routing?suggest=gpu"]);
  expect(store.placementRuntime?.gpus?.[0].memoryFresh).toBe(false);
  expect(store.routingDraft).toBe(draft);
  expect(store.routingDraft?.groups[0].name).toBe("unsaved draft");
  expect(store.routingDraft?.use).toBe("group");

  calls.length = 0;
  memoryFresh = true;
  await vi.advanceTimersByTimeAsync(5000);
  expect(calls).toEqual(["routing?suggest=gpu"]);
  expect(store.placementRuntime?.gpus?.[0].memoryFresh).toBe(true);
  expect(store.routingDraft?.groups[0].name).toBe("unsaved draft");
  stop();
  store.dispose();
});
