// Matching a ceiling sample to a throughput sample on the Performance page.
// Kept out of the component so the exact-timestamp rule can be tested.

import type { Points } from "./perfData";

/**
 * The ceiling recorded at a throughput sample's exact timestamp, or
 * undefined when the series has no point at that time. Deliberately exact:
 * a nearest-point lookup would give a sample whose own limit was omitted
 * (the link query failed for it) a neighbouring sample's ceiling, and the
 * readout would show a percentage for a ceiling it does not have.
 */
export function limitAtTime(limit: Points, t: number): number | undefined {
  const i = limit.t.findIndex((x) => x === t);
  return i < 0 ? undefined : limit.v[i];
}