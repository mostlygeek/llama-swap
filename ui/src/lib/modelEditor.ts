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
  ["Details", ["name", "unlisted", "description", "aliases", "reasoningOffAliases"]],
  ["Routing and limits", ["group", "ttl", "evictCost", "concurrencyLimit", "threads"]],
  ["Startup flags", ["template", "context", "cacheK", "cacheV", "layers", "reasoning", "projector"]],
] as const;

export const labels: Record<string, string> = {
  name: "Display name",
  description: "Description",
  aliases: "Aliases (comma-separated)",
  reasoningOffAliases: "Names with reasoning off (comma-separated)",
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

export const placement = {
  single: "placement.singleMiB",
  replicas: "placement.maxReplicas",
  protected: "placement.protected",
  policyMode: "placement.policy.mode",
  policyGpus: "placement.policy.gpus",
  split: "placement.splitMiB.",
} as const;

export const placementLabels: Record<string, string> = {
  [placement.single]: "Single-GPU memory (MiB)",
  [placement.replicas]: "Simultaneous copies",
  [placement.protected]: "Eviction protection",
  [placement.policyMode]: "Default GPU policy",
  [placement.policyGpus]: "Policy GPU UUIDs (comma-separated)",
};

export const placementChoices: Record<string, string[]> = {
  [placement.replicas]: ["0", "1", "2"],
  [placement.protected]: ["false", "true"],
  [placement.policyMode]: ["auto", "prefer", "force", "split"],
};

export function hasPlacement(values: Record<string, string>) {
  return Object.keys(values).some((key) => key.startsWith("placement."));
}

export function placementGpus(values: Record<string, string>) {
  return Object.keys(values)
    .filter((key) => key.startsWith(placement.split))
    .map((key) => key.slice(placement.split.length));
}

export function fieldLabel(key: string) {
  if (key.startsWith(placement.split)) return `GPU ${key.slice(placement.split.length)}`;
  return labels[key] ?? placementLabels[key] ?? key;
}

export function fieldChoices(key: string, choices: Record<string, string[]>) {
  return choices[key] ?? placementChoices[key];
}

function mib(value: string) {
  if (value.trim() === "") return "Unset";
  const n = Number(value);
  return Number.isInteger(n) && n >= 0 ? `${n.toLocaleString("en-US")} MiB` : `${value} MiB`;
}

export function displayValue(key: string, value: string) {
  if (key === "unlisted") return value === "true" ? "Unlisted" : "Listed";
  if (key === "ttl" && value === "-1") return "Global timeout";
  if (key === "ttl" && value === "0") return "Never unload";
  if (key === placement.single) return value === "0" ? "Disabled" : mib(value);
  if (key === placement.replicas) return { "0": "Default (one copy)", "1": "One copy", "2": "Up to two copies" }[value] ?? value;
  if (key === placement.protected) return value === "true" ? "Protected" : "Not protected";
  if (key === placement.policyMode) return value || "auto";
  if (key === placement.policyGpus) return value || "None";
  if (key.startsWith(placement.split)) return value === "0" ? "Not used" : mib(value);
  return value || (key === "projector" || key === "group" ? "None" : "Default");
}

export function changedFields(original: Record<string, string>, draft: Record<string, string>) {
  return Object.fromEntries(Object.entries(draft).filter(([key, value]) => value !== original[key]));
}
