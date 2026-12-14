import { describe, expect, it } from "vitest";
import { latestUsage } from "./hardwareUsage";

describe("latestUsage", () => {
  it("takes the latest fresh sample per device", () => {
    const u = latestUsage({
      enabled: true,
      now: 100_000,
      devices: [
        { id: "system", kind: "system", index: 0, name: "" },
        { id: "gpu0", kind: "gpu", index: 7, hardwareIndex: 0, name: "Tesla P40" },
      ],
      series: [
        { device: "system", metric: "mem.used", unit: "bytes", source: "", t: [90_000, 99_000], v: [1, 2] },
        { device: "gpu0", metric: "gpu.mem.used", unit: "bytes", source: "", t: [10_000], v: [5] },
        { device: "gpu0", metric: "gpu.power", unit: "watts", source: "", t: [99_500], v: [51.3] },
      ],
    });
    expect(u).toEqual({ memUsed: 2, gpu: {}, power: { 0: 51.3 } });
    expect(latestUsage({ enabled: false, now: 0, devices: [], series: [] })).toEqual({ gpu: {}, power: {} });
  });
});
