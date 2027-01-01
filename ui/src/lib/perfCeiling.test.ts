import { describe, expect, it } from "vitest";
import { limitAtTime } from "./perfCeiling";

describe("limitAtTime", () => {
  const limit = { t: [10000, 20000, 30000], v: [8000, 16000, 16000] };

  it("returns the limit recorded at the sample's exact time", () => {
    expect(limitAtTime(limit, 20000)).toBe(16000);
  });

  it("returns undefined when the sample has no limit of its own", () => {
    // a refresh omitted the limit for this sample; a neighbouring one must
    // not stand in for it
    expect(limitAtTime(limit, 15000)).toBeUndefined();
    expect(limitAtTime(limit, 35000)).toBeUndefined();
  });

  it("returns undefined for an empty limit series", () => {
    expect(limitAtTime({ t: [], v: [] }, 10000)).toBeUndefined();
  });
});