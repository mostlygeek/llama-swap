import { describe, expect, it, vi } from "vitest";
import { ggufSuggestions, repoEmptyMessage } from "./repoSuggestions";
import type { Hit, Repo } from "./manager";

const quant = { name: "Q4", files: ["model.gguf"], size: 1, mmproj: false };

describe("repository empty states", () => {
  it("explains when a repository contains no GGUF", () => {
    expect(repoEmptyMessage({ repo: "Qwen/model", sha: "x", quants: [] }, ""))
      .toBe("This repository has no GGUF files");
  });
  it("explains when a filter has no matches", () => {
    expect(repoEmptyMessage({ repo: "Qwen/model", sha: "x", quants: [quant] }, "Q8"))
      .toBe("No GGUF files match the filter");
  });
});

describe("GGUF repository suggestions", () => {
  it("searches the model name, checks files and returns at most five", async () => {
    const hits: Hit[] = Array.from({ length: 8 }, (_, i) => ({ id: `owner/model-${i}`, downloads: 0, likes: 0, lastModified: "" }));
    const api = vi.fn(async (path: string) => {
      if (path.startsWith("search?")) return hits;
      const id = new URLSearchParams(path.split("?")[1]).get("repo")!;
      return { repo: id, sha: "x", quants: id.endsWith("-0") ? [] : [quant] } satisfies Repo;
    });
    const result = await ggufSuggestions("Qwen/Qwen4-35B-A3B", api as never);
    expect(new URLSearchParams(api.mock.calls[0][0].split("?")[1]).get("q")).toBe("Qwen4-35B-A3B GGUF");
    expect(result.map((hit) => hit.id)).toEqual(hits.slice(1, 6).map((hit) => hit.id));
  });
  it("returns no suggestions when search fails", async () => {
    expect(await ggufSuggestions("owner/model", async () => { throw new Error("offline"); })).toEqual([]);
  });
});
