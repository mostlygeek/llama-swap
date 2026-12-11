import { describe, expect, it } from "vitest";
import { activitySpeedScale } from "./activitySpeedScale";

describe("activitySpeedScale", () => {
  const missing = { samples: 0, p10: 0, p50: 0, p90: 0 };

  it("keeps typical prefill rates visible when large prompts have much higher rates", () => {
    const typical = { samples: 80, p10: 400, p50: 1000, p90: 2000 };
    const large = { samples: 5, p10: 35000, p50: 65000, p90: 90000 };
    const scale = activitySpeedScale([typical, missing, large]);

    expect(scale.logarithmic).toBe(true);
    expect(scale.ticks).toEqual([100, 1000, 10000, 100000]);
    expect(scale.percent(typical.p50)).toBeGreaterThan(20);
    expect(scale.percent(large.p50)).toBeLessThan(100);
    expect(scale.percent(typical.p90)).toBeGreaterThan(scale.percent(typical.p10));
    expect(scale.percent(1000)).toBeCloseTo(100 / 3);
  });

  it("keeps a zero-based linear scale for clustered rates and empty buckets", () => {
    const scale = activitySpeedScale([missing, { samples: 5, p10: 45, p50: 60, p90: 76 }]);

    expect(scale.logarithmic).toBe(false);
    expect(scale.ticks).toEqual([0, 20, 40, 60, 80]);
    expect(scale.percent(60)).toBe(75);
  });
});
