import { writable } from "svelte/store";
import type { ManualPlacementStatus } from "../lib/types";
import { apiFetch } from "../lib/uiAuth";

export class PlacementAPIError extends Error {
  constructor(readonly status: number, message: string) {
    super(message);
    this.name = "PlacementAPIError";
  }
}

export const placementRevision = writable(0);
export const placementStatus = writable<ManualPlacementStatus | null>(null);
export const playgroundEffectiveInstance = writable<string | null>(null);
export const playgroundGPUOverride = writable("");
export const playgroundOverrideReset = writable(0);

async function request(path: string, init?: RequestInit): Promise<Response> {
  const response = await apiFetch(path, init);
  if (!response.ok) {
    const body = (await response.text()).trim();
    const message = response.status === 409
      ? "Placement changed while you were editing. The latest status has been refreshed."
      : body || `Placement request failed (${response.status}).`;
    throw new PlacementAPIError(response.status, message);
  }
  return response;
}

export async function fetchManualPlacement(): Promise<ManualPlacementStatus | null> {
  const response = await apiFetch("/api/placement", { cache: "no-store" });
  if (response.status === 404) {
    placementStatus.set(null);
    return null;
  }
  if (!response.ok) {
    const body = (await response.text()).trim();
    throw new PlacementAPIError(response.status, body || `Placement status unavailable (${response.status}).`);
  }
  const status = await response.json() as ManualPlacementStatus;
  placementStatus.set(status);
  return status;
}

export async function putPlacementPolicy(model: string, mode: string, gpus: string[]): Promise<void> {
  await request("/api/placement/policy", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model, mode, gpus }),
  });
  placementRevision.update((value) => value + 1);
}

export async function previewPlacementMove(model: string, gpus: string[]): Promise<Record<string, unknown>> {
  const response = await request("/api/placement/move/preview", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model, gpus }),
  });
  return await response.json() as Record<string, unknown>;
}

export async function applyPlacementMove(model: string, gpus: string[]): Promise<void> {
  await request("/api/placement/move", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model, gpus, confirm: true }),
  });
  placementRevision.update((value) => value + 1);
}

export async function cancelPlacementMove(model: string): Promise<void> {
  await request("/api/placement/move", {
    method: "DELETE",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model }),
  });
  placementRevision.update((value) => value + 1);
}

export async function reassignPlacementRequest(
  id: string,
  revision: number,
  model: string,
  mode: string,
  gpus: string[],
): Promise<void> {
  await request(`/api/placement/requests/${encodeURIComponent(id)}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ revision, model, mode, gpus }),
  });
  placementRevision.update((value) => value + 1);
}

// pollPlacementWhileActive refreshes placement frequently while a load is in
// flight so queued requests and blockers show up without waiting for the next
// manual refresh. Returns a cleanup function for Svelte effects.
export function pollPlacementWhileActive(intervalMs = 1000): () => void {
  let active = true;
  const refresh = () => {
    if (!active || (typeof document !== "undefined" && document.visibilityState !== "visible")) return;
    void fetchManualPlacement().catch(() => {});
  };
  refresh();
  const timer = setInterval(refresh, intervalMs);
  return () => {
    active = false;
    clearInterval(timer);
  };
}
