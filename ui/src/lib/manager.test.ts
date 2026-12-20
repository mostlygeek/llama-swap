import { afterEach, describe, expect, it, vi } from "vitest";
import {
  manager,
  gpuVramSummary,
  localBlocks,
  bytes,
  eta,
  firstShard,
  localFile,
  hfInput,
  hasRoom,
  suggestedName,
  progressLabel,
  sampleTask,
  localTarget,
  localName,
  localSize,
  incompleteLabel,
  estimateQuery,
  contextOptions,
  quantName,
  memoryParts,
  type Estimate,
  type Task,
} from "./manager";
afterEach(() => vi.unstubAllGlobals());

describe("GPU VRAM summary", () => {
  it("shows physical card count and makes the one-card estimate limit explicit", () => {
    expect(gpuVramSummary(2, 24, "auto")).toBe("2 × 24 GiB VRAM (auto, per card)");
    expect(gpuVramSummary(1, 16, "configured")).toBe("16 GiB VRAM (configured, per card)");
  });
});
it("sends JSON with the manager key only in the header", async () => {
  const fetch = vi.fn().mockResolvedValue(Response.json({ id: "1" }));
  vi.stubGlobal("fetch", fetch);
  expect(await manager("test-key", "download", { dir: "cold" })).toEqual({ id: "1" });
  expect(fetch).toHaveBeenCalledWith(
    "/api/manager/download",
    expect.objectContaining({
      method: "POST",
      redirect: "error",
      mode: "same-origin",
      body: '{"dir":"cold"}',
      headers: { "Content-Type": "application/json", "X-Manager-Key": "test-key" },
    }),
  );
});
it.each([401, 403, 409, 507])("preserves HTTP status %i", async (status) => {
  vi.stubGlobal("fetch", async () => Response.json({ error: "message" }, { status }));
  await expect(manager("", "status")).rejects.toMatchObject({ status, message: "message" });
});
it("formats binary units and remaining time", () => {
  expect(bytes(2 ** 30)).toBe("1 GiB");
  expect(eta(100, 0)).toBe("—");
  expect(eta(121, 2)).toBe("1 min 1 s");
});
it("keeps quantization subdirectories and excludes secondary shards", () => {
  expect(firstShard("m-00002-of-00002.gguf")).toBe(false);
  const file = { path: "/cold/a/b/q/m.gguf", dir: "d", size: 1, parts: 1, missing: 0, registered: null, mmproj: false };
  const disks = [{ id: "d", path: "/cold/", freeBytes: 1, totalBytes: 2, label: "HDD" }];
  expect(localFile(file, disks)).toEqual({ dir: "d", repo: "a/b", file: "q/m.gguf" });
  expect(localFile({ ...file, path: "/cold2/a/b/q/m.gguf" }, disks)).toBeUndefined();
  // A backslash is part of a POSIX file name, not a separator.
  expect(localFile({ ...file, path: "/cold/a/b/q\\name.gguf" }, disks)).toEqual({ dir: "d", repo: "a/b", file: "q\\name.gguf" });
  expect(localFile({ ...file, path: file.path.replace(/a\/b\/q\//, "ornith/") }, disks)).toEqual({
    dir: "d",
    repo: "",
    file: "ornith/m.gguf",
  });
});
it("parses searches and repository, folder and file URLs", () => {
  expect(hfInput(" qwen gguf ")).toEqual({ query: "qwen gguf" });
  expect(hfInput("https://huggingface.co/a/b-GGUF/")).toMatchObject({ repo: "a/b-GGUF" });
  expect(hfInput("a/b")).toMatchObject({ repo: "a/b" });
  expect(hfInput("https://huggingface.co/a/b/blob/main/m-Q4_K_M.gguf")).toMatchObject({
    repo: "a/b",
    quant: "m-Q4_K_M",
  });
  expect(hfInput("https://hf.co/a/b/resolve/main/UD-IQ1_S/m-UD-IQ1_S-00001-of-00002.gguf?download=true")).toMatchObject(
    {
      repo: "a/b",
      quant: "UD-IQ1_S/m-UD-IQ1_S",
    },
  );
  expect(hfInput("https://huggingface.co/a/b/tree/main/UD-Q4_K_XL")).toMatchObject({
    repo: "a/b",
    quant: "UD-Q4_K_XL",
  });
  expect(hfInput("https://huggingface.co/a/b/blob/v1/m.gguf")).toMatchObject({ repo: "a/b", revision: "v1" });
  expect(hfInput("https://huggingface.co/a/b/tree/v1")).toEqual({ query: "https://huggingface.co/a/b/tree/v1", repo: "a/b", revision: "v1" });
});

it("keeps the reserve even at a fractional byte boundary", () => {
  const disk = { id: "a", label: "SSD", path: "/a", totalBytes: 1000, freeBytes: 150 };
  expect(hasRoom(disk, 50, 10)).toBe(true);
  expect(hasRoom(disk, 51, 10)).toBe(false);
  expect(hasRoom({ ...disk, totalBytes: 1001 }, 50, 10)).toBe(false);
  expect(hasRoom({ ...disk, error: "offline" }, 0, 10)).toBe(false);
  expect(hasRoom(undefined, 0, 10)).toBe(false);
  expect(hasRoom(disk, -1, 10)).toBe(false);
});
it.each(["move", "download"] as const)("formats %s progress and omits speed after completion", (kind) => {
  const task: Task = {
    kind,
    id: "1",
    state: "running",
    bytesDone: 512,
    bytesTotal: 1024,
    bytesPerSec: 128,
    title: "demo",
    message: "",
  };
  expect(progressLabel(task)).toBe("512 B of 1 KiB · 128 B/s · ETA 4 s");
  expect(progressLabel({ ...task, state: "done", bytesDone: 1024 })).toBe("1 KiB of 1 KiB");
  expect(progressLabel({ ...task, bytesTotal: 0 })).toBe("");
});
it("suggests a valid registration ID without shard or hardware suffix", () => {
  expect(suggestedName("/x/A+Model-Q4-p40-00001-of-00002.gguf")).toBe("a-model-q4");
  expect(suggestedName("a".repeat(80) + ".GGUF")).toHaveLength(64);
  expect(suggestedName("x.gguf")).toMatch(/^[a-z0-9][a-z0-9._-]{1,63}$/);
  expect(suggestedName("C:\\models\\org\\repo\\Model-Q4.gguf")).toBe("model-q4");
  expect(localName({ ...split, path: "C:\\models\\org\\repo\\Model-Q4.gguf" })).toBe("Model-Q4");
  expect(localName({ ...split, path: "/cold/a/q\\name.gguf" })).toBe("q\\name");
});
const split = {
  dir: "cold",
  path: "/cold/x/Y/Model-Q4-00001-of-00002.gguf",
  size: 2048,
  parts: 2,
  missing: 0,
  registered: null,
  mmproj: false,
};
it("displays one model name and total size but sends the unchanged API path", () => {
  expect(localTarget(split)).toEqual({ dir: "cold", path: split.path });
  expect(localName(split)).toBe("Model-Q4");
  expect(localSize(split)).toBe("2 KiB · 2 parts");
  expect(localSize({ ...split, parts: 1 })).toBe("2 KiB");
});
it("sends the complete local asset set for move and delete", () => {
  const assets = { ...split, paths: ["/assets/a.gguf", "/assets/vae.bin"] };
  expect(localTarget(assets)).toEqual({ dir: "cold", path: split.path, paths: assets.paths });
});
it("reports missing parts separately from the count on disk", () => {
  expect(incompleteLabel({ ...split, missing: 1 })).toBe("incomplete: 1 part missing");
  expect(incompleteLabel({ ...split, missing: 2 })).toBe("incomplete: 2 parts missing");
});
it("uses the same encoded template-specific query for estimates and cache keys", () => {
  const query = (template: string) => estimateQuery("a/b", "q+4", template, 4096, "f16", "proj");
  expect(query("one")).not.toBe(query("two"));
  expect(Object.fromEntries(new URLSearchParams(query("one")))).toEqual({
    repo: "a/b",
    quant: "q+4",
    template: "one",
    ctx: "4096",
    kv: "f16",
    mmproj: "proj",
  });
});
it("accounts for mapped weights and splits KV and projector placement", () => {
  const e = {
    gpuWeightsGiB: 12,
    cpuWeightsGiB: 8,
    kvGiB: 2,
    kvCpuGiB: 0.5,
    mmprojGiB: 1,
    mmprojCpu: true,
    computeGiB: 1,
    cpuMapped: true,
    ramGiB: 2.25,
  } as Estimate;
  expect(memoryParts(e)).toEqual({
    gpu: { weights: 12, kv: 1.5, projector: 0, compute: 1 },
    cpu: { weights: 8, kv: 0.5, projector: 1 },
    runtime: 0.75,
    hostCopy: 0,
    lazy: 0,
  });
  // A RAM copy of a GPU table is not runtime; a lazy table is not in RAM at all.
  const copied = memoryParts({ ...e, hostCopyGiB: 10.73, lazyGiB: 0, ramGiB: 12.98 });
  expect(copied.runtime).toBeCloseTo(0.75);
  expect(memoryParts({ ...e, lazyGiB: 10.73 }).lazy).toBe(10.73);
  const resident = memoryParts({ ...e, cpuMapped: false, mmprojCpu: false, ramGiB: 9.25 });
  expect(resident.runtime).toBe(0.75);
  expect(resident.gpu.projector).toBe(1);
  expect(resident.cpu.projector).toBe(0);
});
it("uses elapsed time for counter-only transfers and preserves reported speeds", () => {
  const task: Task = {
    id: "a",
    kind: "move",
    title: "Test",
    state: "running",
    bytesDone: 4096,
    bytesTotal: 8192,
    bytesPerSec: 0,
    message: "",
  };
  const prior = { ...task, bytesDone: 1024 };
  expect(sampleTask(task, prior, 1500).bytesPerSec).toBe(2048);
  expect(sampleTask(task, { ...prior, id: "b" }, 1500).bytesPerSec).toBe(0);
  expect(sampleTask({ ...task, bytesPerSec: 300 }, prior, 1500).bytesPerSec).toBe(300);
  expect(sampleTask(task, prior, 0).bytesPerSec).toBe(0);
});

describe("localBlocks", () => {
  const disks = [
    { id: "hdd", path: "/m", label: "", freeBytes: 1, totalBytes: 2 },
    { id: "ssd", path: "/s", label: "", freeBytes: 1, totalBytes: 2 },
  ];
  const file = {
    dir: "hdd",
    path: "/m/org/repo/a.gguf",
    size: 1,
    parts: 1,
    missing: 0,
    mmproj: false,
    registered: null,
  };
  const other: Task = {
    id: "o",
    kind: "download",
    title: "x",
    state: "running",
    bytesDone: 0,
    bytesTotal: 0,
    bytesPerSec: 0,
    message: "",
  };
  it("explains every blocked action", () => {
    expect(localBlocks(file, disks, 1, [])).toEqual({ register: "", move: "", delete: "" });
    expect(localBlocks({ ...file, path: "/m/a.gguf" }, disks, 1, []).register).toBe("");
    expect(localBlocks({ ...file, path: "/elsewhere/a.gguf" }, disks, 1, []).register).toMatch(
      /outside the configured disks/,
    );
    expect(localBlocks({ ...file, registered: ["x"] }, disks, 1, [other, other]).delete).toBe("");
    expect(localBlocks({ ...file, missing: 1 }, disks, 1, []).move).toMatch(/resume the download/);
    expect(localBlocks(file, disks, 1, [other, other]).delete).toMatch(/active tasks/);
    const moving = { ...other, kind: "move" as const, path: file.path };
    expect(localBlocks(file, disks, 1, [moving])).toMatchObject({ move: /Moving/, delete: /Moving/ });
    expect(localBlocks(file, disks, 1, [moving]).register).toMatch(/Moving/);
  });
});

it("matches remote GGUF names for registration estimates", () => {
  expect(quantName("IQ2/Qwen-00001-of-00002.gguf")).toBe("IQ2/Qwen");
  expect(quantName("mmproj.gguf")).toBe("mmproj");
  expect(quantName("")).toBe("");
});

it("limits context presets by both the template and the GGUF metadata", () => {
  expect(contextOptions(32768, 1048576)).toEqual([4096, 8192, 16384, 32768]);
  expect(contextOptions(32768, 12000)).toEqual([4096, 8192, 12000]);
  expect(contextOptions(8192, 0)).toEqual([4096, 8192]);
});

it("isolates estimates by placement policy and memory reserve", () => {
  const key = (policy: "gpu" | "balanced", reserve: number) =>
    estimateQuery("org/repo", "Q4", "default", 8192, "f16", "", { policy, reserve });
  expect(key("gpu", 5)).not.toBe(key("balanced", 5));
  expect(key("gpu", 5)).not.toBe(key("gpu", 10));
});
