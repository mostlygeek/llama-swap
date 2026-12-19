import { writable, derived, get } from "svelte/store";
import type {
  Model,
  ActivityPage,
  ActivityDiagnostics,
  ActivityOverview,
  ActivityWindow,
  VersionInfo,
  APIEventEnvelope,
  ReqRespCapture,
  InFlightStats,
  InflightRequestEntry,
  PerformanceResponse,
  UIConfig,
  Profile,
  ProfileState,
  PlaygroundModelType,
  HardwareSnapshot,
  TailcatStatus,
  PeerStatus,
} from "../lib/types";
import { appendActivityFilters, type ActivityFilters } from "../lib/activityFilters";
import { connectServerEvents } from "../lib/serverEvents";
import { apiFetch } from "../lib/uiAuth";
import { connectionState } from "./theme";

// Stores
export const models = writable<Model[]>([]);
export const playgroundModels = writable<Model[]>([]);
export const profiles = writable<Profile[]>([]);
export const activeProfile = writable<string | null>(null);
/**
 * Profile the UI is switching to (null when clearing it), or undefined when
 * no switch is in flight. Every profile control disables while it is set, so
 * two switches never race and the earlier one lands last.
 */
export const pendingProfileSwitch = writable<string | null | undefined>(undefined);
/** True while inference is paused globally. */
export const inferencePaused = writable<boolean>(false);
/** Per-model pause state, keyed by the server's real model ID. */
export const pausedModels = writable<Record<string, boolean>>({});

// Model records used by Playground come from the OpenAI-compatible listing.
export const profileModels = derived(
  playgroundModels,
  ($playgroundModels) => $playgroundModels.filter((model) => model.playgroundType === "profile"),
);
export const selectorModels = derived(
  playgroundModels,
  ($playgroundModels) => $playgroundModels.filter((model) => model.playgroundType === "selector"),
);

export const hasListedModels = derived(playgroundModels, ($playgroundModels) => $playgroundModels.length > 0);
export const activityRevision = writable<number>(0);
export const inFlightRequests = writable<number>(0);
export const inflightRequestEntries = writable<InflightRequestEntry[]>([]);
const defaultUIConfig = (): UIConfig => ({
  activity: { session_id: ["X-Session-ID", "X-Litellm-Session-Id"] },
  helpagent: { disable: false },
});
export const uiConfig = writable<UIConfig>(defaultUIConfig());
/** False when the config sets helpagent.disable, which hides the Help page. */
export const helpAgentEnabled = derived(uiConfig, ($uiConfig) => !$uiConfig.helpagent?.disable);
export const performanceEnabled = writable<boolean>(false);
export const tailcatStatus = writable<TailcatStatus>({ enabled: false, address: "", models: [] });
export const versionInfo = writable<VersionInfo>({
  build_date: "unknown",
  commit: "unknown",
  version: "unknown",
});

let closeAPIEvents: (() => void) | undefined;
let profileRevision = 0;
// Bumped by global pause/resume requests and pauseChanged events, so an HTTP
// response that arrives after newer state cannot overwrite it.
let pauseRevision = 0;
const modelPauseRevisions = new Map<string, number>();
let playgroundModelsRequest = 0;
let playgroundModelsFetch: Promise<Model[]> | null = null;
let playgroundModelsRefreshQueued = false;

export function enableAPIEvents(enabled: boolean): void {
  closeAPIEvents?.();
  closeAPIEvents = undefined;
  if (!enabled) {
    connectionState.set("disconnected");
    activityRevision.set(0);
    inFlightRequests.set(0);
    inflightRequestEntries.set([]);
    uiConfig.set(defaultUIConfig());
    playgroundModelsRequest++;
    playgroundModelsRefreshQueued = false;
    playgroundModelsFetch = null;
    playgroundModels.set([]);
    profiles.set([]);
    activeProfile.set(null);
    profileRevision++;
    pauseRevision++;
    modelPauseRevisions.clear();
    inferencePaused.set(false);
    pausedModels.set({});
    return;
  }

  connectionState.set("connecting");
  closeAPIEvents = connectServerEvents("/api/events", () => {
    // Clear everything on connect to keep things in sync
    activityRevision.update((n) => n + 1);
    inFlightRequests.set(0);
    inflightRequestEntries.set([]);
    uiConfig.set(defaultUIConfig());
    models.set([]);
    playgroundModelsRequest++;
    playgroundModelsRefreshQueued = false;
    playgroundModels.set([]);
    profiles.set([]);
    activeProfile.set(null);
    profileRevision++;
    pauseRevision++;
    modelPauseRevisions.clear();
    inferencePaused.set(false);
    pausedModels.set({});
    connectionState.set("connected");
    void fetchProfiles().catch((error) => console.error(error));
    void fetchTailcatStatus().catch((error) => console.error(error));
  }, (data) => {
    try {
      handleAPIEventMessage(data);
    } catch (err) {
      console.error(data, err);
    }
  }, () => connectionState.set("disconnected"));
}

export function handleAPIEventMessage(data: string): void {
  const message = JSON.parse(data) as APIEventEnvelope;
  switch (message.type) {
    case "modelStatus": {
      const receivedAt = Date.now();
      const newModels = (JSON.parse(message.data) as Model[]).map((m) =>
        m.uptimeMs !== undefined ? { ...m, readyAt: receivedAt - m.uptimeMs } : m,
      );
      // Sort models by name and id
      newModels.sort((a, b) => {
        return (a.name + a.id).localeCompare(b.name + b.id, undefined, { numeric: true });
      });
      models.set(newModels);
      break;
    }

    case "activity": {
      activityRevision.update((n) => n + 1);
      break;
    }

    case "inflight": {
      const stats = JSON.parse(message.data) as InFlightStats;
      const withReceiptTime = (request: InflightRequestEntry): InflightRequestEntry => ({
        ...request,
        client_received_at_ms: performance.now(),
      });
      inflightRequestEntries.update((current) => {
        let requests = current;
        switch (stats.operation) {
          case "snapshot":
            requests = (stats.requests ?? []).map(withReceiptTime);
            break;
          case "upsert": {
            if (!stats.request) break;
            const received = withReceiptTime(stats.request);
            const index = current.findIndex((request) => request.id === received.id);
            requests = index === -1
              ? [...current, received]
              : current.map((request, i) => i === index ? received : request);
            break;
          }
          case "remove":
            requests = current.filter((request) => request.id !== stats.id);
            break;
        }
        requests.sort((a, b) => {
          const byTime = Date.parse(a.timestamp) - Date.parse(b.timestamp);
          return byTime || a.id.localeCompare(b.id, undefined, { numeric: true });
        });
        inFlightRequests.set(requests.length);
        return requests;
      });
      break;
    }

    case "uiConfig": {
      uiConfig.set(JSON.parse(message.data) as UIConfig);
      break;
    }

    case "profileChanged": {
      const state = JSON.parse(message.data) as Pick<ProfileState, "active">;
      profileRevision++;
      activeProfile.set(state.active);
      break;
    }

    case "pauseChanged": {
      const state = JSON.parse(message.data) as { paused: boolean; models?: Record<string, boolean> };
      pauseRevision++;
      inferencePaused.set(state.paused);
      if (state.models) pausedModels.set(state.models);
      break;
    }
  }
}

export async function fetchProfiles(): Promise<ProfileState> {
  const revision = profileRevision;
  const response = await apiFetch("/api/profiles");
  if (!response.ok) {
    throw new Error(`Failed to list profiles: ${response.status}`);
  }
  const state = await response.json() as ProfileState;
  profiles.set(state.profiles);
  if (profileRevision === revision) activeProfile.set(state.active);
  return state;
}

export async function setActiveProfile(name: string | null): Promise<void> {
  if (get(pendingProfileSwitch) !== undefined) {
    throw new Error("A profile switch is already in progress");
  }
  pendingProfileSwitch.set(name);
  try {
    const revision = profileRevision;
    const response = await apiFetch("/api/profiles/active", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name }),
    });
    if (!response.ok) {
      throw new Error(`Failed to switch profile: ${response.status}`);
    }
    const state = await response.json() as Pick<ProfileState, "active">;
    if (profileRevision === revision) activeProfile.set(state.active);
  } finally {
    pendingProfileSwitch.set(undefined);
  }
}

// Fetch version info when connected
connectionState.subscribe(async (status) => {
  if (status === "connected") {
    try {
      const response = await apiFetch("/api/version");
      if (!response.ok) {
        throw new Error(`HTTP error! status: ${response.status}`);
      }
      const data: VersionInfo = await response.json();
      versionInfo.set(data);
    } catch (error) {
      console.error(error);
    }
  }
});

interface ModelListRecord {
  id: string;
  name?: string;
  description?: string;
  capabilities?: Model["capabilities"];
  architecture?: {
    input_modalities?: string[];
    output_modalities?: string[];
  };
  context_length?: number;
  meta?: {
    llamaswap?: {
      type?: PlaygroundModelType | "alias";
      aliases?: string[];
      modelID?: string;
      peerID?: string;
      strategy?: string;
      targets?: string[];
      spillover?: number;
      no_evict?: boolean;
    };
  };
}

async function loadPlaygroundModels(request: number): Promise<Model[]> {
  try {
    const response = await apiFetch("/v1/models");
    if (!response.ok) {
      throw new Error(`HTTP error! status: ${response.status}`);
    }
    const responseData = await response.json() as { data?: ModelListRecord[] };
    const records = responseData.data ?? [];
    const aliasesByModel = new Map<string, Set<string>>();
    for (const record of records) {
      const metadata = record.meta?.llamaswap;
      if (metadata?.aliases) {
        aliasesByModel.set(record.id, new Set(metadata.aliases));
      }
      if (metadata?.type === "alias" && metadata.modelID) {
        const aliases = aliasesByModel.get(metadata.modelID) ?? new Set<string>();
        aliases.add(record.id);
        aliasesByModel.set(metadata.modelID, aliases);
      }
    }
    const newModels = records
      .filter((record) => record.meta?.llamaswap?.type !== "alias")
      .map((record): Model => {
        const metadata = record.meta?.llamaswap;
        const metadataType = metadata?.type;
        const playgroundType: PlaygroundModelType = metadataType && metadataType !== "alias"
          ? metadataType
          : "model";
        return {
          id: record.id,
          state: "unknown",
          name: record.name ?? "",
          description: record.description ?? "",
          unlisted: false,
          peerID: metadata?.peerID ?? "",
          playgroundType,
          aliases: [...(aliasesByModel.get(record.id) ?? [])],
          capabilities: record.capabilities,
          modalities: {
            in: record.architecture?.input_modalities ?? [],
            out: record.architecture?.output_modalities ?? [],
          },
          context_length: record.context_length,
          strategy: metadata?.strategy,
          targets: metadata?.targets ?? [],
          spillover: metadata?.spillover,
          noEvict: metadata?.no_evict,
        };
      });
    newModels.sort((a, b) => {
      return (a.name + a.id).localeCompare(b.name + b.id, undefined, { numeric: true });
    });
    if (request === playgroundModelsRequest) playgroundModels.set(newModels);
    return newModels;
  } catch (error) {
    console.error("Failed to fetch Playground models:", error);
    return [];
  }
}

export function fetchPlaygroundModels(): Promise<Model[]> {
  if (playgroundModelsFetch) {
    playgroundModelsRefreshQueued = true;
    return playgroundModelsFetch;
  }

  const request = ++playgroundModelsRequest;
  const currentFetch = loadPlaygroundModels(request).finally(() => {
    if (playgroundModelsFetch !== currentFetch) return;
    playgroundModelsFetch = null;
    if (playgroundModelsRefreshQueued) {
      playgroundModelsRefreshQueued = false;
      void fetchPlaygroundModels();
    }
  });
  playgroundModelsFetch = currentFetch;
  return currentFetch;
}

export async function getActivity(params: {
  model?: string;
  modelScope?: string[];
  page?: number;
  limit?: number;
  sort?: string;
  order?: "asc" | "desc";
  filters?: ActivityFilters;
  srcPrefix?: string;
} = {}): Promise<ActivityPage> {
  const query = new URLSearchParams();
  if (params.model) query.append("model", params.model);
  for (const model of params.modelScope ?? []) query.append("model_scope", model);
  if (params.page) query.set("page", String(params.page));
  if (params.limit) query.set("limit", String(params.limit));
  if (params.sort) query.set("sort", params.sort);
  if (params.order) query.set("order", params.order);
  if (params.srcPrefix) query.set("src_prefix", params.srcPrefix);
  if (params.filters) appendActivityFilters(query, params.filters);
  const url = query.size > 0 ? `/api/metrics/activity?${query}` : "/api/metrics/activity";

  const response = await apiFetch(url);
  if (!response.ok) {
    throw new Error(`Failed to fetch activity: ${response.status}`);
  }
  return await response.json();
}

export async function fetchTailcatStatus(): Promise<TailcatStatus> {
  const response = await apiFetch("/api/tailcat");
  if (!response.ok) {
    throw new Error(`Failed to fetch Tailcat status: ${response.status}`);
  }
  const status = await response.json() as TailcatStatus;
  tailcatStatus.set(status);
  return status;
}

export async function fetchPeers(): Promise<PeerStatus[]> {
  const response = await apiFetch("/api/peers");
  if (!response.ok) {
    throw new Error(`Failed to fetch peers: ${response.status}`);
  }
  return await response.json() as PeerStatus[];
}

/**
 * Fetches a peer's model catalog now. A no-op for peers without model rules.
 * The model list updates through the events stream when it changes.
 */
export async function refreshPeer(peerID: string): Promise<PeerStatus> {
  const response = await apiFetch(`/api/peers/${encodeURIComponent(peerID)}/refresh`, {
    method: "POST",
  });
  if (!response.ok) {
    // Errors come as {"error":{"message":...}}; fall back to the raw text.
    const text = (await response.text()).trim();
    let message = text;
    try {
      message = (JSON.parse(text) as { error?: { message?: string } }).error?.message ?? text;
    } catch {
      // not JSON
    }
    throw new Error(message || `Failed to refresh peer: ${response.status}`);
  }
  return await response.json() as PeerStatus;
}

export async function getActivityOverview(window: ActivityWindow, models: string[]): Promise<ActivityOverview> {
  return getActivityGraphData("overview", window, models);
}

export async function getActivityDiagnostics(window: ActivityWindow, models: string[]): Promise<ActivityDiagnostics> {
  return getActivityGraphData("diagnostics", window, models);
}

async function getActivityGraphData<T>(view: "overview" | "diagnostics", window: ActivityWindow, models: string[]): Promise<T> {
  const query = new URLSearchParams({ window, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone });
  for (const model of models) query.append("model", model);
  const response = await apiFetch(`/api/metrics/${view}?${query}`);
  if (!response.ok) {
    throw new Error(`Failed to fetch activity ${view}: ${response.status}`);
  }
  return await response.json();
}

export async function unloadAllModels(): Promise<void> {
  try {
    const response = await apiFetch(`/api/models/unload`, {
      method: "POST",
    });
    if (!response.ok) {
      throw new Error(`Failed to unload models: ${response.status}`);
    }
  } catch (error) {
    console.error("Failed to unload models:", error);
    throw error;
  }
}

/** Pauses inference and unloads every local model. */
export async function pauseInference(): Promise<void> {
  await setInferencePaused(true);
}

export async function resumeInference(): Promise<void> {
  await setInferencePaused(false);
}

async function setInferencePaused(paused: boolean): Promise<void> {
  const action = paused ? "pause" : "resume";
  const revision = ++pauseRevision;
  const response = await apiFetch(`/api/models/${action}`, { method: "POST" });
  if (!response.ok) {
    throw new Error(`Failed to ${paused ? "lock" : "unlock"} inference: ${response.status}`);
  }
  const state = await response.json() as { paused: boolean; models?: Record<string, boolean> };
  // A pause blocks until every model stops, so a resume can be sent and
  // answered, and its event delivered, before the pause returns.
  if (pauseRevision === revision) {
    inferencePaused.set(state.paused);
    if (state.models) pausedModels.set(state.models);
  }
}

/** Pauses or resumes inference for one local model. */
export async function setModelPaused(modelID: string, paused: boolean): Promise<void> {
  const action = paused ? "pause" : "resume";
  const revision = (modelPauseRevisions.get(modelID) ?? 0) + 1;
  modelPauseRevisions.set(modelID, revision);
  const eventRevision = pauseRevision;
  const response = await apiFetch(`/api/models/${action}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model: modelID }),
  });
  if (!response.ok) {
    throw new Error(`Failed to ${paused ? "lock" : "unlock"} model ${modelID}: ${response.status}`);
  }
  const state = await response.json() as { paused: boolean };
  if (pauseRevision === eventRevision && modelPauseRevisions.get(modelID) === revision) {
    pausedModels.update((current) => {
      const next = { ...current };
      if (state.paused) next[modelID] = true;
      else delete next[modelID];
      return next;
    });
  }
}

export async function unloadSingleModel(model: string): Promise<void> {
  try {
    const response = await apiFetch(`/api/models/unload/${model}`, {
      method: "POST",
    });
    if (!response.ok) {
      throw new Error(`Failed to unload model: ${response.status}`);
    }
  } catch (error) {
    console.error("Failed to unload model", model, error);
    throw error;
  }
}

export async function cancelInflightRequest(id: string): Promise<void> {
  try {
    const response = await apiFetch(`/api/inflight/${encodeURIComponent(id)}/cancel`, {
      method: "POST",
    });
    if (!response.ok) {
      throw new Error(`Failed to cancel request: ${response.status}`);
    }
  } catch (error) {
    console.error("Failed to cancel inflight request", id, error);
    throw error;
  }
}

export async function loadModel(model: string, signal?: AbortSignal): Promise<void> {
  try {
    const response = await apiFetch(`/upstream/${model}/?_=${Date.now()}`, {
      method: "GET",
      signal,
    });
    if (!response.ok) {
      throw new Error(`Failed to load model: ${response.status}`);
    }
  } catch (error) {
    if (error instanceof DOMException && error.name === "AbortError") {
      return;
    }
    console.error("Failed to load model:", error);
    throw error;
  }
}

export async function getCapture(captureId: string): Promise<ReqRespCapture | null> {
  try {
    const response = await apiFetch(`/api/captures/${encodeURIComponent(captureId)}`);
    if (response.status === 404) {
      return null;
    }
    if (!response.ok) {
      throw new Error(`Failed to fetch capture: ${response.status}`);
    }
    return await response.json();
  } catch (error) {
    console.error("Failed to fetch capture:", error);
    return null;
  }
}

export async function deleteCapture(captureId: string): Promise<void> {
  const response = await apiFetch(`/api/captures/${encodeURIComponent(captureId)}`, {
    method: "DELETE",
  });
  if (!response.ok) {
    throw new Error(`Failed to delete capture: ${response.status}`);
  }
}

export async function checkPerformanceEnabled(): Promise<void> {
  try {
    const response = await apiFetch("/api/performance");
    if (!response.ok) {
      performanceEnabled.set(false);
      return;
    }
    const data = await response.json();
    performanceEnabled.set(data.enabled);
  } catch {
    performanceEnabled.set(false);
  }
}

/** Fetches performance history; after (unix ms) returns only newer readings. */
export async function fetchPerformance(after?: number): Promise<PerformanceResponse | null> {
  try {
    const url = after ? `/api/performance?after=${after}` : "/api/performance";
    const response = await apiFetch(url);
    // 503 with {"enabled": false} means performance monitoring is off
    if (!response.ok && response.status !== 503) {
      throw new Error(`HTTP error! status: ${response.status}`);
    }
    return await response.json();
  } catch (error) {
    console.error("Failed to fetch performance data:", error);
    return null;
  }
}

export async function getHardware(): Promise<HardwareSnapshot> {
  const response = await apiFetch("/api/hardware");
  if (!response.ok) {
    throw new Error(`Failed to fetch hardware: ${response.status}`);
  }
  return await response.json() as HardwareSnapshot;
}
