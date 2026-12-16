import { get, writable } from "svelte/store";
import { apiUrl } from "./apiPath";
import { incognito } from "../stores/incognito";

const sessionPath = "/api/ui/session";
const needsLogin = writable(false);
export const loginRequired = { subscribe: needsLogin.subscribe };
let sessionRevision = 0;
let recheck: Promise<void> | undefined;

export function isAuthRejection(response: Response): boolean {
  return response.status === 401 || response.status === 403;
}

/** Paths that reach a model, where a request may be captured. */
const inferencePrefixes = ["/v1/", "/sdapi/", "/upstream/"];

function fetchUI(path: string, init?: RequestInit): Promise<Response> {
  if (typeof window === "undefined") return fetch(apiUrl(path), init);

  const headers = new Headers(init?.headers);
  headers.set("X-Llama-Swap-UI", "1");
  if (get(incognito) && inferencePrefixes.some((p) => path.startsWith(p))) {
    headers.set("X-Llama-Swap-No-Capture", "true");
  }
  return fetch(apiUrl(path), { ...init, headers });
}

export async function apiFetch(path: string, init?: RequestInit): Promise<Response> {
  const revision = sessionRevision;
  const response = await fetchUI(path, init);
  if (typeof window !== "undefined" && revision === sessionRevision && isAuthRejection(response)) {
    await recheckSession(init?.signal);
  }
  return response;
}

async function recheckSession(signal?: AbortSignal | null): Promise<void> {
  signal?.throwIfAborted();

  const probe = recheck ??= checkSession().then(
    () => {},
    () => {}, // Keep the original API response if the probe fails.
  ).finally(() => {
    if (recheck === probe) recheck = undefined;
  });

  if (!signal) return probe;

  let abort!: () => void;
  const canceled = new Promise<never>((_, reject) => {
    abort = () => reject(signal.reason);
    signal.addEventListener("abort", abort, { once: true });
  });

  try {
    await Promise.race([probe, canceled]);
    signal.throwIfAborted();
  } finally {
    signal.removeEventListener("abort", abort);
  }
}

export async function checkSession(): Promise<Response> {
  const revision = sessionRevision;
  const response = await fetchUI(sessionPath, { cache: "no-store" });
  if (revision === sessionRevision && isAuthRejection(response)) {
    needsLogin.set(true);
  }
  return response;
}

export async function signIn(key: string): Promise<Response> {
  const response = await fetchUI(sessionPath, {
    method: "POST",
    headers: { Authorization: `Bearer ${key}` },
  });
  return response.ok ? checkSession() : response;
}

export function acceptSession(): void {
  sessionRevision++;
  recheck = undefined;
  needsLogin.set(false);
}
