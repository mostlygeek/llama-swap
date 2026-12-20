import { describe, expect, it } from "vitest";
import { playgroundRequestHeaders, playgroundSessionHeaders, playgroundSessionID } from "./playgroundSession";

describe("playground session", () => {
  it("creates one five-character Playground session id", () => {
    expect(playgroundSessionID).toMatch(/^lspg-[a-z0-9]{5}$/);
    expect(playgroundSessionHeaders["X-Session-ID"]).toBe(playgroundSessionID);
  });

  it("keeps non-chat inference headers free of chat-only GPU overrides", () => {
    expect(playgroundRequestHeaders()).toEqual({ "X-Session-ID": playgroundSessionID });
    expect(playgroundRequestHeaders("force:GPU-123")).toEqual({ "X-Session-ID": playgroundSessionID, "X-Llama-Swap-GPU": "force:GPU-123" });
  });
});
