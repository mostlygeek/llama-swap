import { apiFetch } from "./uiAuth";
import { apiUrl } from "./apiPath";

export const managerKeyPath = apiUrl("/api/manager/key");

export type Disk = { id: string; label: string; path: string; freeBytes: number; totalBytes: number; error?: string };
export type Template = { name: string; group: string; defaultCtx: number; maxCtx: number; kvTypes: string[] };
export type Status = {
  registered?: string[];
  dirs: Disk[] | null;
  templates: Template[] | null;
  allowedFlags: string[] | null;
  vramSource?: "config" | "detected";
  ramSource?: "config" | "detected";
  vramGiB: number;
  ramGiB: number;
  running: string[] | null;
  busy: boolean;
  freeMarginPercent: number;
  gpus?: { index: number; uuid: string; name: string; vramMiB: number }[];
  capacityPools?: Record<string, number>;
  gpuPoolAssignments?: Record<string, string>;
  placementActive?: boolean;
  routerUse?: string;
  selectors?: { id: string; targets: string[] }[];
};
export type Hit = { id: string; downloads: number; likes: number; lastModified: string };
export type Quant = { name: string; files: string[]; size: number; mmproj: boolean };
export type Repo = { repo: string; sha: string; quants: Quant[] | null };
export type Estimate = {
  arch: string;
  weightsGiB: number;
  cpuMapped: boolean;
  kvCpuGiB: number;
  mmprojGiB: number;
  mmprojCpu: boolean;
  computeGiB: number;
  layers: number;
  gpuLayers: number;
  placement: string[] | null;
  ctx: number;
  kvType: string;
  trainCtx: number;
  attnLayers: number;
  kvBytesPerToken: number;
  fit: "ok" | "tight" | "no";
  reasons: string[] | null;
  ramGiB: number;
  vramGiB: number;
  kvGiB: number;
  cpuTensors: string[] | null;
  cpuWeightsGiB: number;
  lazyGiB?: number;
  hostCopyGiB?: number;
  gpuWeightsGiB: number;
};
export type Local = {
  dir: string;
  path: string;
  paths?: string[];
  size: number;
  parts: number;
  missing: number;
  registered: string[] | null;
  mmproj: boolean;
};
export type Task = {
  id: string;
  title: string;
  committing?: boolean;
  kind: "move" | "download" | "delete" | "storage-scan" | "settings" | "routing" | "edit";
  path?: string;
  diskPath?: string;
  reservedBytes?: number;
  moveTargetDir?: string;
  moveFinishAvailable?: boolean;
  resume?: { dir: string };
  result?: { path?: string; models?: string[] | null; backup?: string; entries?: StorageDeleteEntry[]; duplicates?: unknown[] };
  state: "queued" | "running" | "done" | "failed" | "cancelled" | "paused" | "interrupted";
  bytesDone: number;
  bytesTotal: number;
  bytesPerSec: number;
  message: string;
  warning?: string;
  error?: string;
};
export type OrphanPart = { path: string; dir: string; size: number; taskId?: string; resumable: boolean };
export type StorageDevice = {
  identity: string;
  paths: string[];
  totalBytes: number;
  freeBytes: number;
  inUseBytes: number;
  unconfiguredBytes: number;
  leftoverBytes: number;
  otherBytes: number;
  error?: string;
};
export type StorageItem = {
  kind: string;
  path: string;
  size: number;
  modifiedAt: string;
  identity: string;
  duplicateOf?: string;
  duplicateInUse?: boolean;
  role?: string;
  folderModelInUse?: boolean;
  group?: string;
};
export type StorageDeleteEntry = { identity: string; path: string; status: "deleted" | "skipped"; code?: string };
export function gpuVramSummary(count: number, vramGiB: number, source: string) {
  const cards = Math.max(1, count);
  return `${cards > 1 ? `${cards} × ` : ""}${vramGiB} GiB VRAM (${source}, per card)`;
}
export class ManagerError extends Error {
  constructor(
    public status: number,
    message: string,
    public code?: string,
    public details?: Record<string, unknown>,
  ) {
    super(message);
  }
}

export async function manager<T>(key: string, route: string, body?: object, signal?: AbortSignal): Promise<T> {
  const post = body !== undefined;
  const response = await apiFetch("/api/manager/" + route, {
    method: post ? "POST" : "GET",
    headers: { "X-Manager-Key": key, ...(post && { "Content-Type": "application/json" }) },
    body: post ? JSON.stringify(body) : undefined,
    mode: "same-origin",
    redirect: "error",
    cache: "no-store",
    signal,
  });
  const data = await response.json().catch(() => undefined);
  if (!response.ok) throw new ManagerError(response.status, data?.error || data?.message || "HTTP error " + response.status, data?.code, data);
  if (data === undefined) throw new Error("Unexpected response from Model Manager.");
  return data;
}

export const active = (task: Task) => ["queued", "running"].includes(task.state);
export function bytes(n: number) {
  const unit = n >= 2 ** 30 ? 3 : n >= 2 ** 20 ? 2 : n >= 1024 ? 1 : 0;
  return (
    (n / 1024 ** unit).toLocaleString(undefined, { maximumFractionDigits: 2 }) + " " + ["B", "KiB", "MiB", "GiB"][unit]
  );
}
export function eta(left: number, speed: number) {
  if (speed <= 0 || left <= 0) return "—";
  const s = Math.ceil(left / speed);
  return s < 60 ? s + " s" : Math.floor(s / 60) + " min " + (s % 60) + " s";
}
export function localFile(file: Local, disks: Disk[]) {
  const disk = disks.find((d) => d.id === file.dir);
  if (!disk) return;
  const normalize = (path: string) => disk.path.startsWith("/") ? path : path.replaceAll("\\", "/");
  const root = normalize(disk.path).replace(/\/+$/, "");
  const normalized = normalize(file.path);
  if (!normalized.startsWith(root + "/")) return;
  const rel = normalized.slice(root.length + 1);
  const [owner, model, ...path] = rel.split("/");
  // Files not in <owner>/<repo>/ were copied by hand: registered by their path on the disk.
  if (!owner || !model || !path.length) return { dir: file.dir, repo: "", file: rel };
  return { dir: file.dir, repo: owner + "/" + model, file: path.join("/") };
}
export function firstShard(path: string) {
  const match = path.match(/-(\d{5})-of-\d{5}\.gguf$/i);
  return !match || match[1] === "00001";
}
// Accepts a search term, "owner/repo" or a Hugging Face URL to a repo, folder or file.
export function hfInput(text: string): { query: string; repo?: string; quant?: string; revision?: string } {
  const query = text.trim();
  const path = query
    .replace(/^(https?:\/\/)?(www\.)?(huggingface\.co|hf\.co)\//i, "")
    .replace(/[?#].*$/, "")
    .replace(/\/+$/, "");
  const parts = path.split("/");
  if (parts.length < 2 || !parts[0] || !parts[1] || /\s/.test(path)) return { query };
  const repo = parts[0] + "/" + parts[1];
  if (!["blob", "resolve", "tree"].includes(parts[2]) || parts.length < 4) return { query, repo };
  const revision = decodeURIComponent(parts[3]);
  if (parts.length < 5) return { query, repo, revision };
  const quant = quantName(decodeURIComponent(parts.slice(4).join("/")));
  return { query, repo, quant, revision };
}

/** Bytes that can still be written before the disk reaches its free-space margin. */
export function usable(disk: Disk, marginPercent: number) {
  return Math.max(0, disk.freeBytes - (disk.totalBytes * marginPercent) / 100);
}

export function hasRoom(disk: Disk | undefined, size: number, marginPercent: number) {
  return (
    !!disk &&
    !disk.error &&
    disk.totalBytes > 0 &&
    size >= 0 &&
    disk.freeBytes - size >= (disk.totalBytes * marginPercent) / 100
  );
}

export const taskStates = {
  queued: "Queued",
  running: "Running",
  done: "Completed",
  failed: "Failed",
  cancelled: "Cancelled",
  paused: "Paused",
  interrupted: "Interrupted",
};

export function progressLabel(task: Task) {
  if (!task.bytesTotal) return "";
  const parts = [bytes(task.bytesDone) + " of " + bytes(task.bytesTotal)];
  if (active(task)) {
    parts.push(bytes(task.bytesPerSec) + "/s", "ETA " + eta(task.bytesTotal - task.bytesDone, task.bytesPerSec));
  }
  return parts.join(" · ");
}

// The file name of a local path; backslashes separate only in Windows paths.
function baseName(path: string) {
  const windows = /^([A-Za-z]:\\|\\\\)/.test(path);
  return path.slice(Math.max(path.lastIndexOf("/"), windows ? path.lastIndexOf("\\") : -1) + 1);
}

export function suggestedName(path: string) {
  const name = quantName(baseName(path))
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^[^a-z0-9]+/, "")
    .slice(0, 64)
    .replace(/(-p40)+$/, "");
  return name.length >= 2 ? name : "model" + (name ? "-" + name : "");
}

export const auxiliary = (name: string) => /(^|[/-])(mtp|dflash2?)([/-]|$)/i.test(name);
export function localName(file: Local) {
  return quantName(baseName(file.path));
}

export function localSize(file: Local) {
  return bytes(file.size) + (file.parts > 1 ? " · " + file.parts.toLocaleString() + " parts" : "");
}

export function incompleteLabel(file: Local) {
  return "incomplete: " + file.missing.toLocaleString() + (file.missing === 1 ? " part missing" : " parts missing");
}

export const localTarget = ({ dir, path, paths }: Local) => ({ dir, path, ...(paths?.length ? { paths } : {}) });
export const diskName = (disk: Disk) => disk.label || disk.id;

export type Placement = { policy: "gpu" | "balanced" | "manual"; reserve: number };

export function estimateQuery(
  repo: string, quant: string, template: string, ctx: number, kv: string, mmproj: string, placement?: Placement,
) {
  const params = new URLSearchParams({ repo, quant, template, ctx: String(ctx), kv, mmproj });
  if (placement) {
    params.set("policy", placement.policy);
    params.set("reserve", String(placement.reserve));
  }
  return params.toString();
}

export function memoryParts(e: Estimate) {
  const gpu = {
    weights: e.gpuWeightsGiB,
    kv: e.kvGiB - e.kvCpuGiB,
    projector: e.mmprojCpu ? 0 : e.mmprojGiB,
    compute: e.computeGiB,
  };
  const cpu = { weights: e.cpuWeightsGiB, kv: e.kvCpuGiB, projector: e.mmprojCpu ? e.mmprojGiB : 0 };
  const hostCopy = e.hostCopyGiB ?? 0;
  const runtime = e.ramGiB - cpu.kv - cpu.projector - hostCopy - (e.cpuMapped ? 0 : cpu.weights);
  return { gpu, cpu, runtime, hostCopy, lazy: e.lazyGiB ?? 0 };
}

// Move tasks may report only byte counters. Use real sample times because tabs can be throttled.
export function sampleTask(task: Task, previous: Task | undefined, elapsedMs: number): Task {
  if (task.bytesPerSec > 0 || task.state !== "running" || previous?.id !== task.id || elapsedMs <= 0) return task;
  const delta = task.bytesDone - previous.bytesDone;
  return delta > 0 ? { ...task, bytesPerSec: (delta * 1000) / elapsedMs } : task;
}

// Why a local file cannot be registered, moved or deleted; "" when it can.
// running: the queued or running tasks.
export function localBlocks(file: Local, disks: Disk[], templates: number, running: Task[]) {
  const busy = running.find((t) => t.path === file.path);
  const incomplete = busy
    ? (busy.kind === "move" ? "Moving" : "Deleting") + " this model; wait for the task to finish"
    : file.missing
      ? incompleteLabel(file) + ", resume the download first"
      : "";
  return {
    register: file.mmproj
      ? "Vision projectors are chosen when registering a model"
      : incomplete ||
        (!localFile(file, disks)
          ? "This file is outside the configured disks"
          : !templates
            ? "No templates in modelManager.templates"
            : ""),
    move: incomplete,
    delete: incomplete || (!file.registered?.length && running.length ? "Wait for active tasks to finish" : ""),
  };
}

// Match the manager's GGUF grouping, including the directory for split quants.
export function quantName(path: string) {
  return path.replace(/(-\d{5}-of-\d{5})?\.gguf$/i, "");
}

export function contextOptions(maxCtx: number, trainCtx: number) {
  const limit = trainCtx > 0 ? Math.min(maxCtx, trainCtx) : maxCtx;
  const options = [4096, 8192, 16384, 32768, 65536, 131072].filter((n) => n < limit);
  if (limit >= 512) options.push(limit);
  return options;
}
