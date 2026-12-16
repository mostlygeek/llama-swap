import { describe, expect, it } from "vitest";
import { tokenRate } from "./activityRate";

describe("tokenRate", () => {
  it("divides tokens by the reported processing seconds", () => {
    // 2000 uncached tokens over 1.5s of prefill: the busy-weighted speed,
    // not the rate over the bucket's wall-clock width.
    expect(tokenRate(2000, 1500)).toBeCloseTo(1333.33, 2);
    expect(tokenRate(400, 5000)).toBe(80);
  });

  it("handles sub-second busy time without flooring it to one second", () => {
    expect(tokenRate(100, 250)).toBe(400);
  });

  it("returns null when no duration was reported", () => {
    // Servers that never time the phase report -1; the bucket has no rate.
    expect(tokenRate(2000, -1)).toBeNull();
    expect(tokenRate(2000, null)).toBeNull();
    expect(tokenRate(2000, undefined)).toBeNull();
    expect(tokenRate(0, 0)).toBeNull();
  });
});
