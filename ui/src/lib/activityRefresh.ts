import type { ActivityFilters } from "./activityFilters";
import type { ActivityLogEntry, ActivityStatsData } from "./types";

export interface ActivityPageParams {
  page: number;
  limit: number;
  sort: string;
  order: "asc" | "desc";
  filters: ActivityFilters;
}

export interface ActivityPageResponse {
  data: ActivityLogEntry[];
  total: number;
  total_pages: number;
}

export interface ActivityRefreshDeps {
  getActivity: (params: ActivityPageParams) => Promise<ActivityPageResponse>;
  getActivityStats: (model?: string) => Promise<ActivityStatsData>;
  onTableUpdate: (res: ActivityPageResponse) => void;
  onStatsState: (state: { stats: ActivityStatsData | null; error: boolean }) => void;
  onTableError?: (error: unknown) => void;
  onStatsError?: (error: unknown) => void;
}

/**
 * Coordinates independent refreshes of the activity table and statistics cards,
 * keeping table errors from discarding valid statistics and dropping stale
 * statistics responses after a model change.
 */
export function createActivityRefresher(deps: ActivityRefreshDeps) {
  let requestID = 0;
  let statsRequestID = 0;

  async function refreshStats(statsModel: string): Promise<void> {
    const statsId = ++statsRequestID;
    const selectedModel = statsModel.trim() || undefined;
    try {
      const activityStats = await deps.getActivityStats(selectedModel);
      if (statsId === statsRequestID) {
        deps.onStatsState({ stats: activityStats, error: false });
      }
    } catch (error) {
      if (statsId === statsRequestID) {
        deps.onStatsState({ stats: null, error: true });
      }
      deps.onStatsError?.(error);
    }
  }

  async function refreshActivity(params: ActivityPageParams, statsModel: string): Promise<void> {
    const id = ++requestID;
    const statsPromise = refreshStats(statsModel);
    try {
      const activity = await deps.getActivity(params);
      if (id === requestID) {
        deps.onTableUpdate(activity);
      }
    } catch (error) {
      deps.onTableError?.(error);
    }
    await statsPromise;
  }

  function invalidateStats(): void {
    statsRequestID++;
    deps.onStatsState({ stats: null, error: false });
  }

  return {
    refreshActivity,
    refreshStats,
    invalidateStats,
  };
}
