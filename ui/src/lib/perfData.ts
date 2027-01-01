// Data helpers for the Performance page: merging /api/performance responses,
// cutting series to a time window and deriving series such as network rates.

import type { PerfDevice, PerfSeries, PerformanceResponse } from "./types";

/** A series' points; t is unix ms, oldest first. */
export interface Points {
  t: number[];
  v: number[];
}

export interface PerfStore {
  devices: Map<string, PerfDevice>;
  /** keyed by seriesKey(device, metric) */
  series: Map<string, PerfSeries>;
  /** newest reading time, for ?after= */
  latest: number;
}

export const seriesKey = (device: string, metric: string) => `${device}\u0000${metric}`;

export function emptyStore(): PerfStore {
  return { devices: new Map(), series: new Map(), latest: 0 };
}

/**
 * Merges a response into the store, appending points newer than what it
 * already has and dropping points older than keepFrom (unix ms). Returns a
 * new store so Svelte sees the change.
 */
export function mergeResponse(store: PerfStore, resp: PerformanceResponse, keepFrom: number): PerfStore {
  const devices = new Map(store.devices);
  for (const d of resp.devices ?? []) devices.set(d.id, d);

  const series = new Map(store.series);
  let latest = store.latest;
  for (const s of resp.series ?? []) {
    const key = seriesKey(s.device, s.metric);
    const prev = series.get(key);
    let t = s.t;
    let v = s.v;
    if (prev) {
      // keep only points newer than the ones we have
      const last = prev.t.length ? prev.t[prev.t.length - 1] : -Infinity;
      let i = 0;
      while (i < t.length && t[i] <= last) i++;
      t = prev.t.concat(t.slice(i));
      v = prev.v.concat(v.slice(i));
    }
    const cut = lowerBound(t, keepFrom);
    if (cut > 0) {
      t = t.slice(cut);
      v = v.slice(cut);
    }
    if (t.length) latest = Math.max(latest, t[t.length - 1]);
    series.set(key, { ...s, t, v });
  }

  // series missing from the response, e.g. from a monitor that stopped,
  // age out too, and devices go once none of their series are left
  const fresh = new Set((resp.series ?? []).map((s) => seriesKey(s.device, s.metric)));
  for (const [key, s] of series) {
    if (fresh.has(key)) continue;
    const cut = lowerBound(s.t, keepFrom);
    if (cut === s.t.length) series.delete(key);
    else if (cut > 0) series.set(key, { ...s, t: s.t.slice(cut), v: s.v.slice(cut) });
  }
  const live = new Set([...series.values()].map((s) => s.device));
  for (const id of devices.keys()) if (!live.has(id)) devices.delete(id);

  return { devices, series, latest };
}

/** Index of the first element of sorted a that is >= x. */
export function lowerBound(a: number[], x: number): number {
  let lo = 0;
  let hi = a.length;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (a[mid] < x) lo = mid + 1;
    else hi = mid;
  }
  return lo;
}

/**
 * The points of p from just before `from` onward, so a line starts at the
 * left edge of the window instead of after it.
 */
export function windowed(p: Points | undefined, from: number): Points {
  if (!p || p.t.length === 0) return { t: [], v: [] };
  const i = Math.max(0, lowerBound(p.t, from) - 1);
  return i === 0 ? p : { t: p.t.slice(i), v: p.v.slice(i) };
}

/**
 * The typical time between points: the median gap. Lines break where a gap
 * is much larger, e.g. while a monitor did not run.
 */
export function typicalStep(p: Points): number {
  if (p.t.length < 2) return 0;
  const gaps: number[] = [];
  for (let i = 1; i < p.t.length; i++) gaps.push(p.t[i] - p.t[i - 1]);
  gaps.sort((a, b) => a - b);
  return gaps[gaps.length >> 1];
}

/** The value at time t, or undefined if no point is within maxGap of t. */
export function valueAt(p: Points, t: number, maxGap: number): number | undefined {
  if (p.t.length === 0) return undefined;
  const i = lowerBound(p.t, t);
  let best = -1;
  if (i < p.t.length) best = i;
  if (i > 0 && (best < 0 || t - p.t[i - 1] <= p.t[best] - t)) best = i - 1;
  if (best < 0 || Math.abs(p.t[best] - t) > maxGap) return undefined;
  return p.v[best];
}

/**
 * The timestamp of the point nearest t, or undefined if no point is within
 * maxGap of t. Matches valueAt's selection, so a series read with valueAt
 * can have its sample time recovered for correlating with another series.
 */
export function timeAt(p: Points, t: number, maxGap: number): number | undefined {
  if (p.t.length === 0) return undefined;
  const i = lowerBound(p.t, t);
  let best = -1;
  if (i < p.t.length) best = i;
  if (i > 0 && (best < 0 || t - p.t[i - 1] <= p.t[best] - t)) best = i - 1;
  if (best < 0 || Math.abs(p.t[best] - t) > maxGap) return undefined;
  return p.t[best];
}

/**
 * How far apart p's points may be before a line breaks: 2.5 of its own
 * intervals, so a monitor polling every 30s is not cut up by a 5s one, but
 * never less than floor.
 */
export function gapOf(p: Points, floor: number): number {
  return Math.max(floor, typicalStep(p) * 2.5);
}

/** The last value if it is no older than maxGap at now, else undefined. */
export function current(p: Points, now: number, maxGap: number): number | undefined {
  const n = p.t.length;
  return n && now - p.t[n - 1] <= maxGap ? p.v[n - 1] : undefined;
}

/** The last value, or undefined. */
export function last(p: Points | undefined): number | undefined {
  return p && p.v.length ? p.v[p.v.length - 1] : undefined;
}

/** Max of the values, or undefined. */
export function maxOf(p: Points): number | undefined {
  let m: number | undefined;
  for (const v of p.v) if (m === undefined || v > m) m = v;
  return m;
}

/**
 * Per-second rate of a counter, e.g. network bytes since boot. A counter
 * that went down (reset, wrap) produces no point.
 */
export function rate(p: Points): Points {
  const out: Points = { t: [], v: [] };
  for (let i = 1; i < p.t.length; i++) {
    const dt = (p.t[i] - p.t[i - 1]) / 1000;
    const dv = p.v[i] - p.v[i - 1];
    if (dt > 0 && dv >= 0) {
      out.t.push(p.t[i]);
      out.v.push(dv / dt);
    }
  }
  return out;
}

/**
 * Combines series point by point at the times they share, e.g. per-core CPU
 * into an average. Times missing from some series use the values present.
 */
export function combine(list: Points[], fn: (values: number[]) => number): Points {
  const byTime = new Map<number, number[]>();
  for (const p of list) {
    for (let i = 0; i < p.t.length; i++) {
      const vs = byTime.get(p.t[i]);
      if (vs) vs.push(p.v[i]);
      else byTime.set(p.t[i], [p.v[i]]);
    }
  }
  const times = [...byTime.keys()].sort((a, b) => a - b);
  return { t: times, v: times.map((t) => fn(byTime.get(t)!)) };
}

export const sum = (vs: number[]) => vs.reduce((a, b) => a + b, 0);
export const mean = (vs: number[]) => (vs.length ? sum(vs) / vs.length : 0);
export const maximum = (vs: number[]) => Math.max(...vs);

const GiB = 1024 ** 3;

/** Formats bytes as GiB with one decimal, or MiB below 1 GiB. */
export function formatBytes(b: number): string {
  if (b >= GiB) return `${(b / GiB).toFixed(1)} GiB`;
  return `${Math.round(b / 1024 ** 2)} MiB`;
}

/** Formats a used/total pair with one unit, e.g. "18.2 / 24.0 GiB". */
export function formatUsedTotal(used: number, total: number): string {
  if (total >= GiB) return `${(used / GiB).toFixed(1)} / ${(total / GiB).toFixed(0)} GiB`;
  return `${Math.round(used / 1024 ** 2)} / ${Math.round(total / 1024 ** 2)} MiB`;
}

/** Formats a byte rate with SI units, e.g. "1.2 MB/s". */
export function formatRate(bps: number): string {
  const units = ["B/s", "kB/s", "MB/s", "GB/s"];
  let v = bps;
  let u = 0;
  while (v >= 1000 && u < units.length - 1) {
    v /= 1000;
    u++;
  }
  return `${v >= 100 || u === 0 ? v.toFixed(0) : v.toFixed(1)} ${units[u]}`;
}

/** A "nice" upper bound for an axis that starts at 0. */
export function niceMax(v: number): number {
  if (!(v > 0)) return 1;
  const pow = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10]) {
    if (v <= m * pow) return m * pow;
  }
  return 10 * pow;
}

/** Shortens common GPU name prefixes, e.g. "NVIDIA GeForce RTX 3090" -> "RTX 3090". */
export function shortGpuName(name: string): string {
  return name
    .replace(/\s*(\((TM|R)\)|™|®)/gi, "")
    .replace(/^NVIDIA\s+(GeForce\s+)?/i, "")
    .replace(/^AMD\s+(Radeon\s+)?/i, "Radeon ")
    .trim();
}
