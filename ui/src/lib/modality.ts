// Groups the tasks that llama-swap records (hint.Task) by what they work with,
// for showing the graphs and table columns that suit them.

import type { ActivityLogEntry, EmbeddingResults, ImageResults, VideoResults } from "./types";

export const modalities = [
  { key: "text", label: "Text", tasks: ["chat", "rerank", "token_count", "decision", "realtime"] },
  { key: "image", label: "Images", tasks: ["image_generation", "image_edit"] },
  { key: "video", label: "Video", tasks: ["video_generation"] },
  { key: "audio", label: "Audio", tasks: ["speech", "transcription", "audio"] },
  { key: "embedding", label: "Embeddings", tasks: ["embedding"] },
  // Rows without a task, and tasks that are missing above.
  { key: "other", label: "Other", tasks: [] },
] as const;

export type Modality = (typeof modalities)[number]["key"];

export function modalityOf(task: string | undefined): Modality {
  return modalities.find(({ tasks }) => (tasks as readonly string[]).includes(task ?? ""))?.key ?? "other";
}

export function modalityLabel(key: Modality): string {
  return modalities.find((modality) => modality.key === key)!.label;
}

/** The modalities of the recorded tasks, in display order. */
export function recordedModalities(tasks: readonly string[]): Modality[] {
  const recorded = new Set(tasks.map(modalityOf));
  return modalities.map(({ key }) => key).filter((key) => recorded.has(key));
}

/** Adds up the requests of each modality's tasks, in display order. */
export function modalityRequests(tasks: Record<string, number[]>, buckets: number): { modality: Modality; values: number[] }[] {
  return recordedModalities(Object.keys(tasks)).map((modality) => {
    const values = new Array<number>(buckets).fill(0);
    for (const [task, counts] of Object.entries(tasks)) {
      if (modalityOf(task) === modality) counts.forEach((count, i) => values[i] += count);
    }
    return { modality, values };
  });
}

/** The recorded tasks to ask the API for. None selects everything. */
export function modalityTasks(key: Modality | null, recorded: readonly string[]): string[] {
  if (key === null) return [];
  if (key === "other") return recorded.filter((task) => modalityOf(task) === "other");
  return [...modalities.find((modality) => modality.key === key)!.tasks];
}

/**
 * The modality to show, or null for everything. A choice that was never
 * recorded for these models is ignored. If all there is belongs to one
 * modality other than text, that is shown without having to choose it.
 */
export function activeModality(choice: string, recorded: readonly string[] | null): Modality | null {
  if (recorded === null) {
    return modalities.find(({ key }) => key === choice && key !== "other")?.key ?? null;
  }
  const available = recordedModalities(recorded);
  if (available.length === 1) return available[0] === "text" ? null : available[0];
  return available.find((key) => key === choice) ?? null;
}

const commonColumns = ["id", "time", "src", "model"];

/** The table columns shown for a modality until the user picks others. */
export const modalityColumns: Record<Modality, readonly string[]> = {
  text: [...commonColumns, "task", "resp_status_code", "cached", "prompt", "generated", "prompt_speed", "gen_speed", "duration", "capture"],
  image: [...commonColumns, "task", "task_status", "count", "size", "steps", "duration", "capture"],
  video: [...commonColumns, "task_status", "seconds", "size", "steps", "duration", "capture"],
  audio: [...commonColumns, "task", "task_status", "duration", "capture"],
  embedding: [...commonColumns, "task", "task_status", "prompt", "count", "dimensions", "duration", "capture"],
  other: [...commonColumns, "task", "req_path", "task_status", "duration", "capture"],
};

type Row = Pick<ActivityLogEntry, "task" | "task_status" | "task_results">;
type AnyResults = ImageResults & VideoResults & EmbeddingResults;

/** One result of a row, for table columns that several kinds of task share. */
export function taskResult(row: Row, name: keyof AnyResults): number | undefined {
  return (row.task_results as AnyResults | undefined)?.[name];
}

export function formatResult(row: Row, name: keyof AnyResults): string {
  const value = taskResult(row, name);
  return value === undefined ? "-" : value.toLocaleString();
}

export function formatSize(row: Row): string {
  const width = taskResult(row, "width");
  const height = taskResult(row, "height");
  return width && height ? `${width}×${height}` : "-";
}

export function formatSeconds(row: Row): string {
  const seconds = taskResult(row, "seconds");
  return seconds === undefined ? "-" : `${seconds.toLocaleString()}s`;
}

/** What a task made, in one line. Text is described by its token counts. */
export function formatOutput(row: Row): string {
  const modality = modalityOf(row.task);
  if (modality === "text" || modality === "other") return "-";
  if (row.task_status && row.task_status !== "completed") return row.task_status;
  const { count, steps, dimensions }: AnyResults = row.task_results ?? {};
  const size = formatSize(row);
  const parts: string[] = [];
  if (modality === "video") {
    parts.push(formatSeconds(row), size);
  } else {
    const each = modality === "embedding" ? (dimensions ? `${dimensions}d` : "-") : size;
    if (count && each !== "-") parts.push(`${count} × ${each}`);
    else parts.push(count ? String(count) : each);
  }
  if (steps) parts.push(`${steps} steps`);
  return parts.filter((part) => part !== "-").join(" · ") || "-";
}
