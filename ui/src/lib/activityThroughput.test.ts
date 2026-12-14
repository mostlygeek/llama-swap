import { describe, expect, it } from "vitest";
import { bucketTokenRates } from "./activityThroughput";
import type { ActivityUsage } from "./types";

const usage = (over: Partial<ActivityUsage>): ActivityUsage => {
  const base = {
    requests: 1,
    http_errors: 0,
    input_tokens: 0,
    output_tokens: 0,
    cache_tokens: 0,
    busy_ms: 0,
    prefill_ms: 0,
    ...over,
  };
  // The timed population mirrors the full population unless overridden.
  return {
    ...base,
    timed_input_tokens: over.timed_input_tokens ?? base.input_tokens,
    timed_cache_tokens: over.timed_cache_tokens ?? base.cache_tokens,
  };
};

describe("bucketTokenRates", () => {
  it("rates output by busy time and uncached input by prefill time", () => {
    // 3h bucket that was busy 30min: 185400 tokens over 1800s of busy time.
    const rates = bucketTokenRates(usage({
      input_tokens: 30000, cache_tokens: 8310, output_tokens: 185400,
      busy_ms: 1800000, prefill_ms: 30000,
    }));

    expect(rates.output).toBeCloseTo(103);
    expect(rates.uncachedInput).toBeCloseTo(723);
    expect(rates.usedPrefillFallback).toBe(false);
    expect(rates.prefillCoverage).toBe(1);
  });

  it("falls back to busy time for input when prefill time is unreported", () => {
    const rates = bucketTokenRates(usage({
      input_tokens: 4500, cache_tokens: 500, output_tokens: 2000,
      busy_ms: 50000, prefill_ms: -1,
    }));

    expect(rates.uncachedInput).toBeCloseTo(80);
    expect(rates.usedPrefillFallback).toBe(true);
  });

  it("rates only the timed rows when prefill coverage is partial", () => {
    // One request with prefill timing (100 tokens, 100ms) beside one
    // without (900 tokens); busy time covers both.
    const rates = bucketTokenRates(usage({
      input_tokens: 1000, output_tokens: 0,
      busy_ms: 2000, prefill_ms: 100,
      timed_input_tokens: 100, timed_cache_tokens: 0,
    }));

    expect(rates.uncachedInput).toBeCloseTo(1000);
    expect(rates.prefillCoverage).toBeCloseTo(0.1);
    expect(rates.usedPrefillFallback).toBe(false);
  });

  it("reports no uncached input rate and zero coverage when the timed rows are fully cached", () => {
    const rates = bucketTokenRates(usage({
      input_tokens: 1000, cache_tokens: 900, output_tokens: 0,
      busy_ms: 2000, prefill_ms: 100,
      timed_input_tokens: 100, timed_cache_tokens: 100,
    }));

    expect(rates.uncachedInput).toBeNull();
    expect(rates.prefillCoverage).toBe(0);
  });

  it("keeps full coverage when the bucket has no uncached tokens to cover", () => {
    const rates = bucketTokenRates(usage({
      input_tokens: 1000, cache_tokens: 1000, output_tokens: 0,
      busy_ms: 2000, prefill_ms: 100,
    }));

    expect(rates.uncachedInput).toBeNull();
    expect(rates.prefillCoverage).toBe(1);
  });

  it("reports no rate without busy time instead of 0, NaN or Infinity", () => {
    const rates = bucketTokenRates(usage({
      input_tokens: 100, output_tokens: 500, busy_ms: 0, prefill_ms: 0,
    }));

    expect(rates.output).toBeNull();
    expect(rates.uncachedInput).toBeNull();
    expect(rates.usedPrefillFallback).toBe(false);
  });

  it("reports no rate for token kinds absent from a bucket even with busy time", () => {
    const rates = bucketTokenRates(usage({
      requests: 3, input_tokens: 1000, cache_tokens: 1000, output_tokens: 0,
      busy_ms: 4000, prefill_ms: 1000,
    }));

    expect(rates.output).toBeNull();
    expect(rates.uncachedInput).toBeNull();
    expect(rates.usedPrefillFallback).toBe(false);
  });
});