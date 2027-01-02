import { modalities } from "./modality";

export const activityTabs = ["graphs", "diagnostics", "table"] as const;

export type ActivityTab = (typeof activityTabs)[number];

/** A saved tab, or "graphs" when the saved value is missing or unknown. */
export function normalizeActivityTab(value: unknown): ActivityTab {
  return activityTabs.includes(value as ActivityTab) ? (value as ActivityTab) : "graphs";
}

const modalityChoices = new Set<string>(["all", ...modalities.map(({ key }) => key)]);

/** A saved per-tab modality choice, falling back to "all" for each tab. */
export function normalizeActivityModalities(value: unknown): Record<ActivityTab, string> {
  const result: Record<ActivityTab, string> = { graphs: "all", diagnostics: "all", table: "all" };
  if (typeof value !== "object" || value === null) return result;
  for (const tab of activityTabs) {
    const choice = (value as Record<string, unknown>)[tab];
    if (typeof choice === "string" && modalityChoices.has(choice)) result[tab] = choice;
  }
  return result;
}
