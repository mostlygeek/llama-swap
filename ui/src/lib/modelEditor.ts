export type EditForm = {
  id: string;
  base: string;
  values: Record<string, string>;
  choices: Record<string, string[]>;
  divergent?: string[];
};

export type EditReview = {
  preview: string;
  memory?: { vram: number; ram: number; fit: string; ctx: number; train: number } | null;
};

export const sections = [
  ["Details", ["name", "unlisted", "description", "aliases"]],
  ["Routing and limits", ["group", "ttl", "evictCost", "concurrencyLimit", "threads"]],
  ["Startup flags", ["template", "context", "cacheK", "cacheV", "layers", "reasoning", "projector"]],
] as const;

export const labels: Record<string, string> = {
  name: "Display name",
  description: "Description",
  aliases: "Aliases (comma-separated)",
  unlisted: "Visibility",
  group: "Group",
  ttl: "Idle timeout (seconds)",
  evictCost: "Eviction cost",
  concurrencyLimit: "Concurrent requests",
  threads: "OMP_NUM_THREADS",
  context: "Context (tokens)",
  template: "Template",
  cacheK: "Key cache",
  cacheV: "Value cache",
  layers: "GPU layers",
  reasoning: "Reasoning",
  projector: "Vision projector",
};

export function displayValue(key: string, value: string) {
  if (key === "unlisted") return value === "true" ? "Unlisted" : "Listed";
  if (key === "ttl" && value === "-1") return "Global timeout";
  if (key === "ttl" && value === "0") return "Never unload";
  return value || (key === "projector" || key === "group" ? "None" : "Default");
}

export function changedFields(original: Record<string, string>, draft: Record<string, string>) {
  return Object.fromEntries(Object.entries(draft).filter(([key, value]) => value !== original[key]));
}
