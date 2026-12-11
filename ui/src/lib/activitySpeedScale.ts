import { niceMax } from "./perfData";
import type { ActivitySpeed } from "./types";

export function activitySpeedScale(speeds: ActivitySpeed[]) {
  const populated = speeds.filter((speed) => speed.samples > 0);
  const low = Math.min(...populated.map((speed) => speed.p10));
  const high = Math.max(...populated.map((speed) => speed.p90));
  if (low > 0 && high / low >= 20) {
    const first = Math.floor(Math.log10(low));
    const last = Math.ceil(Math.log10(high));
    const step = Math.ceil((last - first) / 4);
    const ticks: number[] = [];
    for (let exponent = first; exponent < last; exponent += step) {
      ticks.push(10 ** exponent);
    }
    ticks.push(10 ** last);
    return {
      ticks,
      logarithmic: true,
      percent: (value: number) => 100 * (Math.log10(value) - first) / (last - first),
    };
  }
  const max = niceMax(high);
  return {
    ticks: [0, max / 4, max / 2, 3 * max / 4, max],
    logarithmic: false,
    percent: (value: number) => 100 * value / max,
  };
}
