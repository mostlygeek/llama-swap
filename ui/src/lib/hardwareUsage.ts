import type { PerformanceResponse } from "./types";

export type Usage = { memUsed?: number; gpu: Record<number, number>; power: Record<number, number> };

/** Latest memory in use from the performance monitor, skipping samples older than a minute. */
export function latestUsage(p: PerformanceResponse): Usage {
  const usage: Usage = { gpu: {}, power: {} };
  if (!p.enabled) return usage;
  const devices = new Map(p.devices.map((d) => [d.id, d]));
  for (const s of p.series) {
    const i = s.t.length - 1;
    if (i < 0 || p.now - s.t[i] > 60_000) continue;
    const device = devices.get(s.device);
    if (s.metric === "mem.used" && device?.kind === "system") usage.memUsed = s.v[i];
    if (s.metric === "gpu.mem.used" && device?.kind === "gpu" && device.hardwareIndex !== undefined) usage.gpu[device.hardwareIndex] = s.v[i];
    if (s.metric === "gpu.power" && device?.kind === "gpu" && device.hardwareIndex !== undefined) usage.power[device.hardwareIndex] = s.v[i];
  }
  return usage;
}
