import { describe, expect, it } from "vitest";
import {
  combine,
  current,
  emptyStore,
  formatRate,
  gapOf,
  mean,
  mergeResponse,
  niceMax,
  rate,
  seriesKey,
  shortGpuName,
  sum,
  timeAt,
  typicalStep,
  valueAt,
  windowed,
} from "./perfData";
import type { PerformanceResponse } from "./types";

const resp = (t: number[], v: number[]): PerformanceResponse => ({
  enabled: true,
  now: t[t.length - 1],
  devices: [{ id: "gpu", kind: "gpu", index: 0, name: "G" }],
  series: [{ device: "gpu", metric: "gpu.temp", unit: "celsius", source: "x", t, v }],
});

describe("mergeResponse", () => {
  it("appends only newer points and trims old ones", () => {
    let s = mergeResponse(emptyStore(), resp([1, 2, 3], [10, 20, 30]), 0);
    s = mergeResponse(s, resp([3, 4], [30, 40]), 2);
    const series = s.series.get(seriesKey("gpu", "gpu.temp"))!;
    expect(series.t).toEqual([2, 3, 4]);
    expect(series.v).toEqual([20, 30, 40]);
    expect(s.latest).toBe(4);
    expect(s.devices.get("gpu")?.name).toBe("G");
  });

  it("ages out series and devices missing from the response", () => {
    let s = mergeResponse(emptyStore(), resp([1, 2, 3], [10, 20, 30]), 0);
    const empty: PerformanceResponse = { enabled: true, now: 4, devices: [], series: [] };
    s = mergeResponse(s, empty, 2);
    expect(s.series.get(seriesKey("gpu", "gpu.temp"))!.t).toEqual([2, 3]);
    s = mergeResponse(s, empty, 10);
    expect(s.series.size).toBe(0);
    expect(s.devices.size).toBe(0);
  });
});

describe("series helpers", () => {
  const p = { t: [0, 5000, 10000, 30000], v: [1, 2, 3, 4] };

  it("windowed keeps the point before the window", () => {
    expect(windowed(p, 6000).t).toEqual([5000, 10000, 30000]);
    expect(windowed(undefined, 0).t).toEqual([]);
  });

  it("typicalStep is the median gap", () => {
    expect(typicalStep(p)).toBe(5000);
  });

  it("valueAt returns the nearest point within maxGap", () => {
    expect(valueAt(p, 6000, 2000)).toBe(2);
    expect(valueAt(p, 20000, 2000)).toBeUndefined();
  });

  it("timeAt returns the sample time valueAt selects", () => {
    expect(timeAt(p, 6000, 2000)).toBe(5000);
    expect(timeAt(p, 20000, 2000)).toBeUndefined();
    expect(timeAt({ t: [], v: [] }, 0, 2000)).toBeUndefined();
  });

  it("gapOf uses the series' own interval, at least floor", () => {
    expect(gapOf({ t: [0, 30000, 60000], v: [1, 2, 3] }, 12500)).toBe(75000);
    expect(gapOf({ t: [0, 1000], v: [1, 2] }, 12500)).toBe(12500);
  });

  it("current drops a last value older than maxGap", () => {
    expect(current(p, 31000, 2000)).toBe(4);
    expect(current(p, 40000, 2000)).toBeUndefined();
  });

  it("rate skips counter resets", () => {
    expect(rate({ t: [0, 1000, 2000, 3000], v: [0, 100, 50, 150] })).toEqual({ t: [1000, 3000], v: [100, 100] });
  });

  it("combine joins series by time", () => {
    const a = { t: [1, 2], v: [10, 20] };
    const b = { t: [1, 2], v: [30, 40] };
    expect(combine([a, b], mean)).toEqual({ t: [1, 2], v: [20, 30] });
    expect(combine([a, { t: [2], v: [5] }], sum)).toEqual({ t: [1, 2], v: [10, 25] });
  });
});

describe("formatting", () => {
  it("niceMax rounds up", () => {
    expect(niceMax(0)).toBe(1);
    expect(niceMax(17)).toBe(20);
    expect(niceMax(310)).toBe(400);
  });

  it("formatRate uses SI units", () => {
    expect(formatRate(964)).toBe("964 B/s");
    expect(formatRate(3100)).toBe("3.1 kB/s");
    expect(formatRate(250_000)).toBe("250 kB/s");
  });

  it("shortGpuName drops vendor prefixes", () => {
    expect(shortGpuName("NVIDIA GeForce RTX 3090")).toBe("RTX 3090");
    expect(shortGpuName("AMD Radeon AI PRO R9700")).toBe("Radeon AI PRO R9700");
    // names from Windows drivers carry trademark marks
    expect(shortGpuName("AMD Radeon(TM) Graphics")).toBe("Radeon Graphics");
    expect(shortGpuName("Intel(R) Arc(TM) A770 Graphics")).toBe("Intel Arc A770 Graphics");
    expect(shortGpuName("NVIDIA GeForce RTX 3070 Ti Laptop GPU")).toBe("RTX 3070 Ti Laptop GPU");
  });
});
