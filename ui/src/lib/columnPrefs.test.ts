import { describe, expect, it } from "vitest";

import { mergeColumnVisibility } from "./columnPrefs";

describe("mergeColumnVisibility", () => {
  const defaults = { model: true, queue_ms: false, decode_ms: false };

  it("keeps hidden defaults for columns added after the settings were saved", () => {
    // Saved before the timing columns existed: their keys are absent.
    const saved = { model: true, time: false };
    expect(mergeColumnVisibility(defaults, saved)).toEqual({
      model: true,
      time: false,
      queue_ms: false,
      decode_ms: false,
    });
  });

  it("lets every saved explicit choice win", () => {
    const saved = {
      model: false,
      queue_ms: true,
      decode_ms: true,
    };
    expect(mergeColumnVisibility(defaults, saved)).toEqual({
      model: false,
      queue_ms: true,
      decode_ms: true,
    });
  });

  it("returns plain defaults when nothing was saved", () => {
    expect(mergeColumnVisibility(defaults, {})).toEqual(defaults);
  });
});
