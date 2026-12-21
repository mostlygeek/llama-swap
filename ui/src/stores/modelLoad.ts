import { writable } from "svelte/store";
import { loadModel, unloadSingleModel } from "./api";
import type { ManualPlacementStatus, Model } from "../lib/types";

export const pendingLoads = writable<Record<string, boolean>>({});
const loadControllers = new Map<string, AbortController>();

export async function handleLoadModel(id: string): Promise<void> {
  if (isPending(id)) return;

  const controller = new AbortController();
  loadControllers.set(id, controller);
  pendingLoads.update((p) => ({ ...p, [id]: true }));
  try {
    await loadModel(id, controller.signal);
  } catch (e) {
    console.error(e);
  } finally {
    loadControllers.delete(id);
    pendingLoads.update((p) => {
      const next = { ...p };
      delete next[id];
      return next;
    });
  }
}

export function cancelLoad(id: string): void {
  loadControllers.get(id)?.abort();
}

export function isPending(id: string): boolean {
  let val = false;
  pendingLoads.subscribe((p) => (val = !!p[id]))();
  return val;
}

export function onToggleLoad(m: Model): void {
  if (m.state === "stopped" && isPending(m.id)) {
    cancelLoad(m.id);
  } else if (m.state === "stopped") {
    void handleLoadModel(m.id);
  } else if (m.state === "ready") {
    void unloadSingleModel(m.id);
  }
}

// loadingPercent is the reported loading progress as a whole percentage, or
// undefined when the model is not starting or its upstream reports none. It
// rounds down so a load that is not finished never shows 100%.
export function loadingPercent(m: Model | undefined): number | undefined {
  if (m?.state !== "starting" || m.loadingProgress === undefined) return undefined;
  return Math.floor(Math.min(Math.max(m.loadingProgress, 0), 1) * 100);
}

// loadingMessage is the upstream's reported loading step while starting.
export function loadingMessage(m: Model | undefined): string {
  return m?.state === "starting" ? (m.loadingMessage ?? "") : "";
}

export function statusDotColor(m: Model | undefined): string {
  if (!m) return "bg-muted-foreground/40";
  if (m.state === "ready") return "bg-success";
  if (m.state === "starting" || m.state === "stopping") return "bg-warning";
  return "bg-muted-foreground/40";
}

export interface QueuedModelStatus {
  waitingFor?: string;
  label: string;
}

function matchesModel(model: Model, identifier: string, models: Model[]): boolean {
  if (model.id === identifier || model.aliases?.includes(identifier)) return true;
  const found = models.find((candidate) => candidate.id === identifier || candidate.aliases?.includes(identifier));
  if (!found) return false;
  if (found.id === model.id || found.aliases?.includes(model.id)) return true;
  return (found.aliases ?? []).some((alias) => model.aliases?.includes(alias));
}

// queuedModelStatus reports a stopped model whose placement request is still
// pending because another model holds the load lock. Once the request is
// active the live starting state takes over.
export function queuedModelStatus(
  model: Model | undefined,
  models: Model[],
  placement: ManualPlacementStatus | null | undefined,
): QueuedModelStatus | undefined {
  if (!model || !placement) return undefined;
  if (model.state !== "stopped" && model.state !== "unknown") return undefined;
  const pending = placement.requests.some((request) =>
    (request.state === "pending" || request.state === "queued" || request.state === "waiting") &&
    matchesModel(model, request.model, models)
  );
  if (!pending) return undefined;

  const loadingInstance = placement.instances.find((instance) =>
    instance.state === "loading" && !matchesModel(model, instance.model, models)
  );
  const startingModel = models.find((candidate) =>
    candidate.state === "starting" && !matchesModel(model, candidate.id, models)
  );
  const waitingFor = loadingInstance?.model ?? startingModel?.id;
  return {
    waitingFor,
    label: waitingFor ? `queued (waiting for ${waitingFor} to load)` : "queued",
  };
}
