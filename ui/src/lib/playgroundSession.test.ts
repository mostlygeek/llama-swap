import { describe, expect, it } from "vitest";
import { playgroundRequestHeaders, playgroundSessionHeaders, playgroundSessionID, setPlaygroundGPUOverride } from "./playgroundSession";

describe("playground session", () => {
  it("creates one five-character Playground session id", () => {
    expect(playgroundSessionID).toMatch(/^lspg-[a-z0-9]{5}$/);
    expect(playgroundSessionHeaders["X-Session-ID"]).toBe(playgroundSessionID);
  });

  it("adds only the selected destination override to inference headers", () => {
    setPlaygroundGPUOverride("force:GPU-123");
    expect(playgroundRequestHeaders()).toEqual({ "X-Session-ID": playgroundSessionID, "X-Llama-Swap-GPU": "force:GPU-123" });
    setPlaygroundGPUOverride("");
    expect(playgroundRequestHeaders()).toEqual({ "X-Session-ID": playgroundSessionID });
  });
});
