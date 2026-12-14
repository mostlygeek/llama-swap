import { afterEach, expect, it, vi } from "vitest";
import { createCatalogTurn, catalogMessages, catalogTool } from "./managerAgent";

let callCatalog: ReturnType<typeof createCatalogTurn>;
const signal = new AbortController().signal;
const query = (query: string, offset = 0) => callCatalog(catalogTool.function.name, { query, offset }, signal);
function setup(data: unknown, key: string | null = "private-key") {
  vi.stubGlobal("sessionStorage", { getItem: () => key });
  callCatalog = createCatalogTurn();
  const fetch = vi.fn(async () => Response.json(data));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}
afterEach(() => vi.unstubAllGlobals());

it("uses the current manager session for a bounded, read-only search", async () => {
  const fetch = setup(Array.from({ length: 11 }, (_, i) => ({ id: "org/qwen" + i, downloads: 123 })));
  const result = await query("Qwen4");
  expect(JSON.parse(result.text).results).toHaveLength(10);
  expect(JSON.parse(result.text).nextOffset).toBe(10);
  expect(result.text).not.toContain("private-key");
  expect(fetch).toHaveBeenCalledWith("/api/manager/search?q=Qwen4&sort=downloads",
    expect.objectContaining({ method: "GET", headers: { "X-Manager-Key": "private-key" }, signal }));
  expect(JSON.parse((await query("Qwen4", 10)).text).results).toHaveLength(1);
  expect((await query(" Qwen4 ")).isError).toBe(true);
  expect(fetch).toHaveBeenCalledTimes(1);
  vi.stubGlobal("sessionStorage", { getItem: () => null });
  expect((await query("Qwen4", 5)).isError).toBe(true);
  expect(fetch).toHaveBeenCalledTimes(1);
});

it("lists model sizes across shards without projectors or draft models", async () => {
  const fetch = setup({ quants: [
    { name: "IQ2", files: ["1", "2"], size: 2 ** 31 },
    { name: "mmproj", mmproj: true }, { name: "mtp-Qwen4" },
  ] });
  expect(JSON.parse((await query("org/Qwen4")).text).results).toEqual([{ quant: "IQ2", parts: 2, size: "2 GiB" }]);
  expect(fetch).toHaveBeenCalledWith("/api/manager/repo?repo=org%2FQwen4", expect.anything());
});

it("rejects write tools, URLs, malformed requests and locked sessions before fetch", async () => {
  const fetch = setup([]);
  expect((await callCatalog("manager__download", { query: "Qwen4" }, signal)).isError).toBe(true);
  expect((await query("https://example.org")).isError).toBe(true);
  expect((await query("Qwen4", -1)).isError).toBe(true);
  expect(fetch).not.toHaveBeenCalled();
  const locked = setup([], null);
  expect((await query("Qwen4")).isError).toBe(true);
  expect(locked).not.toHaveBeenCalled();
});

it("excludes old tool payloads and reasoning from a catalog turn", () => {
  const history = catalogMessages([
    { role: "tool", content: "long result", tool_call_id: "1" },
    { role: "assistant", content: "Qwen4", reasoning_content: "private reasoning" },
    { role: "user", content: "Which quant?" },
  ]);
  expect(history.slice(1)).toEqual([{ role: "assistant", content: "Qwen4" }, { role: "user", content: "Which quant?" }]);
});
