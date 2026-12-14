import type { ActivityUsage } from "./types";

export interface BucketTokenRates {
  // Tokens per second of busy time, or null when the bucket has neither the
  // tokens to rate nor the busy time to divide by. The uncached input rate
  // prefers the server-reported prefill time and falls back to busy time
  // when no prefill time was reported.
  output: number | null;
  uncachedInput: number | null;
  // True when the uncached input rate could only use busy time because the
  // bucket has no reported prefill time.
  usedPrefillFallback: boolean;
  // Share of the bucket's uncached tokens covered by the uncached input
  // rate's numerator; below 1 when some rows reported no prefill time.
  prefillCoverage: number;
}

export function bucketTokenRates(bucket: ActivityUsage): BucketTokenRates {
  const busyMs = bucket.busy_ms > 0 ? bucket.busy_ms : 0;
  const prefillMs = bucket.prefill_ms > 0 ? bucket.prefill_ms : 0;
  const uncached = bucket.input_tokens - bucket.cache_tokens;
  const timedUncached = bucket.timed_input_tokens - bucket.timed_cache_tokens;
  let uncachedInput: number | null = null;
  let usedPrefillFallback = false;
  let prefillCoverage = 1;
  if (prefillMs > 0) {
    // Only rows that reported prefill time belong in this rate; dividing
    // the bucket's whole uncached count by partial prefill time inflates it.
    if (timedUncached > 0) {
      uncachedInput = timedUncached * 1000 / prefillMs;
    }
    // 0 when no timed row carries uncached tokens; stays 1 when the bucket
    // has none to cover.
    if (uncached > 0) {
      prefillCoverage = timedUncached / uncached;
    }
  } else if (uncached > 0 && busyMs > 0) {
    uncachedInput = uncached * 1000 / busyMs;
    usedPrefillFallback = true;
  }
  return {
    output: bucket.output_tokens > 0 && busyMs > 0 ? bucket.output_tokens * 1000 / busyMs : null,
    uncachedInput,
    usedPrefillFallback,
    prefillCoverage,
  };
}