import { describe, it, expect } from "vitest";
import { parseSSEChat } from "./captureSse";

function chunk(delta: Record<string, unknown>): string {
  return `data: ${JSON.stringify({ choices: [{ delta }] })}`;
}

describe("parseSSEChat", () => {
  it("does not duplicate reasoning when both reasoning_content and reasoning are present", () => {
    const stream = [
      chunk({ reasoning_content: "Let me ", reasoning: "Let me " }),
      chunk({ reasoning_content: "think.", reasoning: "think." }),
      chunk({ content: "42" }),
      "data: [DONE]",
    ].join("\n\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "Let me think.",
      content: "42",
    });
  });

  it("reads reasoning from either key when only one is present", () => {
    const stream = [
      chunk({ reasoning_content: "first " }),
      chunk({ reasoning: "second" }),
      chunk({ content: "answer" }),
    ].join("\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "first second",
      content: "answer",
    });
  });

  it("keeps both compact and spaced data fields in a capture", () => {
    const stream = [
      'data:{"choices":[{"delta":{"reasoning":"think"}}]}',
      'data:{"choices":[{"delta":{"content":"hel"}}]}',
      chunk({ content: "lo" }),
      "data:[DONE]",
    ].join("\r\n\r\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "think",
      content: "hello",
    });
  });

  it("skips non-data and malformed lines", () => {
    const stream = [
      ": keep-alive",
      "data: {not json",
      chunk({ content: "ok" }),
      "data: [DONE]",
    ].join("\n");

    expect(parseSSEChat(stream)).toEqual({
      reasoning: "",
      content: "ok",
    });
  });
});
