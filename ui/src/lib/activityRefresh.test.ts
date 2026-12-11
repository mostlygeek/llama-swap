import { describe, expect, it, vi } from "vitest";
import { createActivityRefresher } from "./activityRefresh";
import { emptyActivityFilters } from "./activityFilters";
import type { ActivityStatsData } from "./types";

function makeStats(totalRequests: number): ActivityStatsData {
  return {
    total_requests: totalRequests,
    total_input_tokens: totalRequests * 10,
    total_output_tokens: totalRequests * 20,
    total_cache_tokens: 0,
    prompt_histogram: null,
    gen_histogram: null,
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe("createActivityRefresher", () => {
  it("updates statistics even when getActivity fails", async () => {
    const statsStates: Array<{ stats: ActivityStatsData | null; error: boolean }> = [];
    const onTableUpdate = vi.fn();
    const onTableError = vi.fn();
    const expectedStats = makeStats(4);

    const refresher = createActivityRefresher({
      getActivity: vi.fn().mockRejectedValue(new Error("table failed")),
      getActivityStats: vi.fn().mockResolvedValue(expectedStats),
      onTableUpdate,
      onStatsState: (state) => statsStates.push(state),
      onTableError,
    });

    await refresher.refreshActivity(
      { page: 1, limit: 25, sort: "id", order: "desc", filters: emptyActivityFilters() },
      "m1",
    );

    expect(onTableUpdate).not.toHaveBeenCalled();
    expect(onTableError).toHaveBeenCalledTimes(1);
    expect(statsStates).toEqual([{ stats: expectedStats, error: false }]);
  });

  it("ignores obsolete responses after switching models", async () => {
    const first = deferred<ActivityStatsData>();
    const second = deferred<ActivityStatsData>();
    const statsStates: Array<{ stats: ActivityStatsData | null; error: boolean }> = [];
    const getActivityStats = vi
      .fn()
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise);

    const refresher = createActivityRefresher({
      getActivity: vi.fn(),
      getActivityStats,
      onTableUpdate: vi.fn(),
      onStatsState: (state) => statsStates.push(state),
    });

    const p1 = refresher.refreshStats("model-a");
    refresher.invalidateStats();
    const p2 = refresher.refreshStats("model-b");

    const modelBStats = makeStats(7);
    second.resolve(modelBStats);
    first.resolve(makeStats(99));
    await Promise.all([p1, p2]);

    expect(statsStates).toEqual([
      { stats: null, error: false },
      { stats: modelBStats, error: false },
    ]);
  });

  it("sets unavailable state when the current statistics request fails", async () => {
    const statsStates: Array<{ stats: ActivityStatsData | null; error: boolean }> = [];

    const refresher = createActivityRefresher({
      getActivity: vi.fn(),
      getActivityStats: vi.fn().mockRejectedValue(new Error("stats failed")),
      onTableUpdate: vi.fn(),
      onStatsState: (state) => statsStates.push(state),
    });

    await refresher.refreshStats("model-a");

    expect(statsStates).toEqual([{ stats: null, error: true }]);
  });
});
