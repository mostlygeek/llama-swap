import type { PerfDevice } from "./types";

export interface InflightGPUDisplay {
  label: string;
  title: string;
}

export function inflightGPUDisplay(ids: string[] | undefined, devices: PerfDevice[]): InflightGPUDisplay {
  if (!ids?.length) return { label: "—", title: "GPU assignment unavailable" };
  const resolved = ids.map((id) => {
    const normalized = id.toLowerCase();
    const device = devices.find((candidate) =>
      candidate.uuid?.toLowerCase() === normalized ||
      candidate.id.toLowerCase() === normalized ||
      candidate.id.toLowerCase() === `uuid:${normalized}`
    ) ?? (/^\d+$/.test(id)
      ? devices.find((candidate) => candidate.index === Number(id))
      : undefined);
    const label = device
      ? `GPU${device.index}`
      : id.length > 14
        ? `${id.slice(0, 8)}…${id.slice(-4)}`
        : id;
    const identity = device?.uuid || id;
    const title = device ? `${device.name} · ${identity}` : id;
    return { label, title };
  });
  return {
    label: resolved.map((item) => item.label).join(" + "),
    title: resolved.map((item) => item.title).join("; "),
  };
}

export function inflightModelLabel(model: string, requestedModel?: string): string {
  return requestedModel && requestedModel !== model ? `${requestedModel} → ${model}` : model;
}

export function requestHeader(
  headers: Record<string, string> | undefined,
  name: string
): string {
  if (!headers) return "";
  const wanted = name.toLowerCase();
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === wanted) return value;
  }
  return "";
}

export function sessionID(
  headers: Record<string, string> | undefined,
  sessionHeaders: string[]
): string {
  for (const name of sessionHeaders) {
    const value = requestHeader(headers, name);
    if (value) return value;
  }
  return "";
}

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let value = bytes / 1024;
  let unit = units[0];
  for (let i = 1; i < units.length && value >= 1024; i++) {
    value /= 1024;
    unit = units[i];
  }
  return `${value.toFixed(value >= 10 ? 1 : 2)} ${unit}`;
}

export function liveElapsedMs(
  serverElapsedMs: number,
  receivedAtMs: number | undefined,
  nowMs: number
): number {
  return serverElapsedMs + Math.max(0, nowMs - (receivedAtMs ?? nowMs));
}
