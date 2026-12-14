import type { Draft } from "./managerSettings";
import type { RoutingDraft } from "./managerRouting";

// Merge only changes made since the last successful read. Treat ordered
// lists as a unit so concurrent additions or deletions are never lost.
function changed<T>(previous: T, draft: T, latest: T): T {
  const before = JSON.stringify(previous);
  const local = JSON.stringify(draft);
  const remote = JSON.stringify(latest);
  if (local === before || local === remote) return latest;
  if (remote === before) return draft;
  throw new Error("Overlapping edits detected. Discard conflicting edits or reload before saving.");
}

export function mergeSettings(previous: Draft, draft: Draft, latest: Draft): Draft {
  return {
    ...latest,
    dirs: changed(previous.dirs, draft.dirs, latest.dirs),
    templates: changed(previous.templates, draft.templates, latest.templates),
    vramGiB: changed(previous.vramGiB, draft.vramGiB, latest.vramGiB),
    ramGiB: changed(previous.ramGiB, draft.ramGiB, latest.ramGiB),
    freeMarginPercent: changed(previous.freeMarginPercent, draft.freeMarginPercent, latest.freeMarginPercent),
  };
}

export function mergeRouting(previous: RoutingDraft, draft: RoutingDraft, latest: RoutingDraft, saved: string) {
  const models = saved !== "models";
  const router = saved !== "router";
  if (models) latest.groups = changed(previous.groups, draft.groups, latest.groups);
  if (router) latest.use = changed(previous.use, draft.use, latest.use);
  const old = new Map(previous.rows.map((r) => [r.id, r]));
  const rows = new Map(latest.rows.map((r) => [r.id, r]));
  for (const local of draft.rows) {
    const before = old.get(local.id);
    const row = rows.get(local.id);
    if (!before) continue;
    if (!row) {
      if ((models && (before.group !== local.group || before.ttl !== local.ttl)) ||
          (router && before.vram !== local.vram)) {
        throw new Error("An edited model was removed. Reload the page before saving.");
      }
      continue;
    }
    if (models) {
      row.group = changed(before.group, local.group, row.group);
      row.ttl = changed(before.ttl, local.ttl, row.ttl);
    }
    if (router && !before.estimated) row.vram = changed(before.vram, local.vram, row.vram);
    if (models && local.group && local.group !== before.group && !latest.groups.some((g) => g.name === row.group)) {
      throw new Error(`Group ${local.group} was removed. Reload the page before saving.`);
    }
  }
  return latest;
}
