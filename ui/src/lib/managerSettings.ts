import type { Disk, Template } from "./manager";

export const kvTypes = ["f16", "bf16", "q8_0", "q5_1", "q5_0", "q4_1", "q4_0"];
export type Directory = Pick<Disk, "id" | "label" | "path"> & { kind?: "gguf" | "assets" };
export type Mount = Pick<Disk, "path" | "freeBytes" | "totalBytes"> & {
  device: string;
  fstype: string;
  readOnly: boolean;
  kind: "ssd" | "hdd" | "";
};

// A new dir for a detected disk: id from the mount name, label from the disk
// kind, path = the mount. All three stay editable.
export function dirFromMount(mount: Mount, dirs: Directory[]): Directory {
  const base =
    (mount.path === "/" ? "root" : mount.path.split("/").filter(Boolean).pop()!)
      .toLowerCase()
      .replace(/[^a-z0-9_-]+/g, "-")
      .replace(/^[-_]+/, "")
      .slice(0, 28) || "disk";
  let id = base;
  for (let n = 2; dirs.some((d) => d.id === id); n++) id = base + "-" + n;
  const kind = mount.kind.toUpperCase();
  const label = kind && !dirs.some((d) => d.label === kind) ? kind : kind ? kind + " " + id : id;
  return { id, label, path: mount.path };
}
type Command = Omit<Template, "name"> & { cmd: string; ttl: number };
export type Settings = {
  dirs: Directory[];
  vramGiB: number;
  ramGiB: number;
  freeMarginPercent: number;
  downloadLimitMBps?: number;
  allowedFlags: string[];
  templates: Record<string, Command>;
};
type WireSettings = Omit<Settings, "dirs" | "templates" | "allowedFlags" | "downloadLimitMBps"> & {
  downloadLimitMBps?: number;
  dirs: Directory[] | null;
  templates: Record<string, Command> | null;
  allowedFlags: string[] | null;
};
export type SettingsResponse = {
  configSha: string;
  settings: WireSettings;
  detected?: { vramGiB?: number; ramGiB?: number; ramUsedGiB?: number; ramCacheGiB?: number; gpu?: string; gpus?: { index: number; uuid: string; name: string; vramMiB: number }[] };
  groups: string[];
  mounts: Mount[];
  startup?: Startup;
};
export type Startup = {
  config: string;
  configDir: string;
  listen: string;
  tlsCertFile: string;
  tlsKeyFile: string;
  listenTailcat: string;
  watchConfig: boolean;
};

export function draftFrom(settings: WireSettings) {
  return {
    dirs: (settings.dirs ?? []).map(({ id, label, path }) => ({ id, label, path })),
    ramGiB: settings.ramGiB,
    vramGiB: settings.vramGiB,
    freeMarginPercent: settings.freeMarginPercent,
    downloadLimitMBps: settings.downloadLimitMBps,
    flags: (settings.allowedFlags ?? []).join(", "),
    templates: Object.entries(settings.templates ?? {}).map(([name, t]) => ({
      name,
      cmd: t.cmd,
      group: t.group,
      ttl: t.ttl,
      defaultCtx: t.defaultCtx,
      maxCtx: t.maxCtx,
      kvTypes: [...(t.kvTypes ?? [])],
    })),
  };
}
export type Draft = ReturnType<typeof draftFrom>;

export function clampDefaultContext(template: Draft["templates"][number]) {
  if (Number.isFinite(template.maxCtx) && template.defaultCtx > template.maxCtx) {
    template.defaultCtx = template.maxCtx;
  }
}

export function settingsFrom(draft: Draft): Settings {
  const { dirs, vramGiB, ramGiB, freeMarginPercent, downloadLimitMBps, flags, templates } = draft;
  return {
    dirs,
    vramGiB,
    ramGiB,
    freeMarginPercent,
    ...(downloadLimitMBps === undefined ? {} : { downloadLimitMBps }),
    allowedFlags: flags
      .split(",")
      .map((f) => f.trim())
      .filter(Boolean),
    templates: Object.fromEntries(templates.map(({ name, ...values }) => [name, values])),
  };
}

export function validationError(d: Draft) {
  const ids = d.dirs.map((row) => row.id);
  if (ids.some((id) => !/^[a-z0-9][a-z0-9_-]{0,31}$/.test(id)))
    return "Use 1–32 lowercase letters, digits, underscores or hyphens for disk IDs. Start with a letter or digit.";
  if (new Set(ids).size !== ids.length) return "Each disk needs a unique ID.";
  if (d.dirs.some((row) => !/^(?:\/|[A-Za-z]:[\\/]|\\\\[^\\]+\\[^\\]+)/.test(row.path))) return "Enter an absolute path for each disk.";
  if (
    ![d.ramGiB, d.vramGiB, d.freeMarginPercent, d.downloadLimitMBps ?? 0].every((v) => Number.isFinite(v) && v >= 0) ||
    d.freeMarginPercent > 100
  )
    return "Check the memory limits and free-space margin.";
  if (new Set(d.templates.map((t) => t.name)).size !== d.templates.length) return "Each template needs a unique name.";
  for (const t of d.templates) {
    if (!/^[a-z0-9][a-z0-9_-]{0,31}$/.test(t.name))
      return "Enter a valid template name (1–32 lowercase letters, digits, underscores or hyphens, starting with a letter or digit).";
    if (!t.cmd.trim() || !t.group || !t.kvTypes.length)
      return "Choose a group, a command and at least one KV type for " + t.name + ".";
    if (![t.ttl, t.defaultCtx, t.maxCtx].every((n) => Number.isInteger(n) && n >= 0) || t.defaultCtx < 512 || t.defaultCtx > t.maxCtx)
      return "Check TTL and context sizes for " + t.name + ".";
  }
  return "";
}

export function detectionLabel(value?: number, device?: string) {
  const memory =
    value && value > 0 ? value.toLocaleString(undefined, { maximumFractionDigits: 2 }) + " GiB" : "unknown";
  return "Auto (detected: " + memory + (device ? ", " + device : "") + ")";
}
