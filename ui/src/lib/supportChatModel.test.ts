import { describe, expect, it } from "vitest";
import { chooseLoadedToolModel, hasInFlightModelRequest, trimSupportHistory } from "./supportChatModel";
import type { ChatMessage, Model } from "./types";

const toolModel = (id: string, extra: Partial<Model> = {}): Model => ({
  id, name: id, description: "", state: "unknown", unlisted: false, peerID: "",
  capabilities: { function_calling: true }, ...extra,
});

describe("support chat model selection", () => {
  it("keeps the selected tool model when it is already loaded, otherwise prefers a loaded tool model", () => {
    const available = [toolModel("cold"), toolModel("hot", { aliases: ["hot-alias"] })];
    const runtime = [toolModel("hot", { state: "ready" }), toolModel("cold", { state: "stopped" })];
    expect(chooseLoadedToolModel(available, runtime, "cold")).toBe("hot");
    expect(chooseLoadedToolModel(available, runtime, "hot-alias")).toBe("hot");
  });

  it("does not select an unloaded model", () => {
    expect(chooseLoadedToolModel([toolModel("cold")], [toolModel("cold", { state: "stopped" })], "")).toBeUndefined();
  });

  it("recognizes requests through a model alias", () => {
    const available = [toolModel("model", { aliases: ["alias"] })];
    expect(hasInFlightModelRequest("alias", available, [{ id: "1", model: "model", timestamp: "", req_path: "", method: "POST", remote_ip: "", req_headers: {}, resp_headers: {}, resp_bytes: 0, elapsed_ms: 0 }])).toBe(true);
    expect(hasInFlightModelRequest("alias", available, [])).toBe(false);
  });
});

describe("support chat context trimming", () => {
  it("keeps system and newest complete turns within the input budget", () => {
    const messages: ChatMessage[] = [
      { role: "system", content: "system prompt" },
      ...Array.from({ length: 10 }, (_, index) => [
        { role: "user" as const, content: `${index}: ${"u".repeat(500)}` },
        { role: "assistant" as const, content: `${index}: ${"a".repeat(500)}` },
      ]).flat(),
    ];
    const trimmed = trimSupportHistory(messages, 2048, []);
    expect(trimmed[0]).toEqual(messages[0]);
    expect(trimmed.some((message) => message.content === messages[1].content)).toBe(false);
    expect(trimmed.at(-1)?.content).toBe(messages.at(-1)?.content);
    expect(trimmed.length).toBeGreaterThan(2);
  });

  it("leaves history untouched when model context is unknown", () => {
    const messages = [{ role: "user" as const, content: "recent" }];
    expect(trimSupportHistory(messages, undefined, [])).toBe(messages);
  });
});
