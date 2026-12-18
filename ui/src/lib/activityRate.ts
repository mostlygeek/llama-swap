/** Token throughput from the processing time of the requests counted. */
export function tokenRate(tokens: number, durationMs: number | null | undefined): number | null {
  if (durationMs == null || durationMs <= 0) return null;
  return tokens / (durationMs / 1000);
}
