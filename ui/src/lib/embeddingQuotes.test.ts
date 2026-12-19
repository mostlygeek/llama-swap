import { describe, expect, it } from "vitest";
import { QUOTES, randomQuote } from "./embeddingQuotes";

describe("randomQuote", () => {
  it("has 128 different quotes", () => {
    expect(QUOTES).toHaveLength(128);
    expect(new Set(QUOTES).size).toBe(128);
  });

  it("never repeats the current text", () => {
    expect(randomQuote(QUOTES[0], () => 0)).toBe(QUOTES[1]);
    expect(randomQuote(QUOTES[127], () => 0.9999)).toBe(QUOTES[126]);
  });
});
