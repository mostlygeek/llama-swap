// Persistence helpers for table column state.

import type { VisibilityState } from "@tanstack/table-core";

/**
 * Merge saved column visibility over the columns' defaults.
 *
 * Settings saved before a column existed lack its key, and TanStack treats a
 * missing key as VISIBLE — so without the merge, newly added hidden-by-
 * default columns appear for every returning user. Defaults fill the gaps;
 * saved choices always win.
 */
export function mergeColumnVisibility(
  defaults: VisibilityState,
  saved: VisibilityState
): VisibilityState {
  return { ...defaults, ...saved };
}
