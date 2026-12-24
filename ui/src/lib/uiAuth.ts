import { get, writable } from "svelte/store";
import { apiUrl } from "./apiPath";
import { incognito } from "../stores/incognito";

const sessionPath = "/api/ui/session";
const sessionHeader = "X-Llama-Swap-Session";
// Marks a probe that may renew the session: page loads, clicks and key
// presses. The probe after a refused request leaves it out, so requests the
// UI makes in the background never keep a session alive.
const renewHeader = "X-Llama-Swap-Renew";
const needsLogin = writable(false);
export const loginRequired = { subscribe: needsLogin.subscribe };
// True while the UI runs on a browser session it can end, as opposed to no
// auth at all.
const sessionActive = writable(false);
export const signedIn = { subscribe: sessionActive.subscribe };

/** How often, at most, using the UI renews its browser session. */
export const RENEW_INTERVAL_MS = 60_000;
/**
 * How long a renewal, or sign-out's DELETE, may take before it is cancelled.
 * A cancelled request can no longer set or clear the cookie, so sign-out
 * waits at most this long for renewals in flight.
 */
export const SESSION_REQUEST_TIMEOUT_MS = 10_000;
let sessionRevision = 0;
let recheck: Promise<void> | undefined;

export function isAuthRejection(response: Response): boolean {
  return response.status === 401 || response.status === 403;
}

/** Paths that reach a model, where a request may be captured. */
const inferencePrefixes = ["/v1/", "/sdapi/", "/sdcpp/", "/upstream/"];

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

// The renewing probes in flight. Their answers set the session cookie again,
// so signing out waits for all of them rather than racing any.
const renewals = new Set<Promise<void>>();
// While signing out, nothing starts a renewal.
let signingOut = false;
// Renewals answered with a session so far. A probe refused after one of
// those, though it was sent before, saw the cookie that renewal replaced.
let renewedSessions = 0;

/**
 * Probes the browser session. With renew, the server also extends it; only
 * someone using the UI should ask for that.
 */
export async function checkSession(renew = false): Promise<Response> {
  const revision = sessionRevision;
  const renewedBefore = renewedSessions;
  const deadline = renew ? new AbortController() : undefined;
  const timer = deadline && setTimeout(() => deadline.abort(), SESSION_REQUEST_TIMEOUT_MS);
  const request = fetchUI(sessionPath, {
    cache: "no-store",
    headers: renew ? { [renewHeader]: "1" } : undefined,
    signal: deadline?.signal,
  });
  if (renew) {
    const settled = request.then(() => {}, () => {}).finally(() => clearTimeout(timer));
    renewals.add(settled);
    void settled.then(() => renewals.delete(settled));
  }
  const response = await request;
  const renewed = renew && response.ok && response.headers.get(sessionHeader) === "1";
  if (renewed) renewedSessions++;
  const refused = isAuthRejection(response) && renewedSessions === renewedBefore;
  if (revision === sessionRevision && refused) {
    needsLogin.set(true);
  }
  // Another failure, such as a proxy's 502, says nothing about the session.
  if (revision === sessionRevision && (response.ok || refused)) {
    sessionActive.set(response.ok && response.headers.get(sessionHeader) === "1");
  }
  // A renewal answered after another probe saw the old cookie refused has
  // just set a valid one, so the sign-in that probe asked for isn't needed.
  if (renewed) {
    needsLogin.set(false);
  }
  return response;
}

// The sign-out in progress, so a second press joins it rather than sending
// another DELETE.
let signOutAttempt: Promise<string | undefined> | undefined;

/**
 * Ends the browser session and starts the UI over. The new page drops
 * everything the signed-in UI loaded and shows sign-in as a page of its own.
 * Over the running UI, sign-in is a modal dialog, which makes the rest of the
 * page inert, and with it the fill menus password managers add to the page.
 * When the server can't be reached or refuses, the page stays as it is and
 * the returned message says why.
 *
 * Pressing the sign-out button counts as activity, so it can start a renewal
 * just before. A renewal's answer would set the cookie again if it came after
 * this one's, so this stops renewals and waits for those in flight to be
 * answered or cancelled at their deadline; it never deletes the cookie while
 * one could still land. A DELETE not answered within
 * SESSION_REQUEST_TIMEOUT_MS is reported as unconfirmed, and signing out can
 * be tried again.
 */
export function signOut(): Promise<string | undefined> {
  signOutAttempt ??= endSession().finally(() => {
    signOutAttempt = undefined;
  });
  return signOutAttempt;
}

async function endSession(): Promise<string | undefined> {
  signingOut = true;
  // Each renewal settles within SESSION_REQUEST_TIMEOUT_MS, answered or
  // cancelled.
  await Promise.all(renewals);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), SESSION_REQUEST_TIMEOUT_MS);
  let response: Response;
  try {
    response = await fetchUI(sessionPath, { method: "DELETE", signal: controller.signal });
  } catch {
    signingOut = false;
    return controller.signal.aborted
      ? "llama-swap didn't confirm the sign-out. Try again."
      : "Could not reach llama-swap to sign out.";
  } finally {
    clearTimeout(timer);
  }
  if (!response.ok) {
    signingOut = false;
    return `Sign-out failed (HTTP ${response.status}).`;
  }
  window.location.reload();
}

/**
 * Renews the browser session while someone uses the UI. Moving between its
 * pages only fetches data, and the server renews a session from its probe
 * alone, so that requests the UI makes in the background never keep a tab
 * left open signed in. So a click or key press anywhere sends the probe, at
 * most once a minute; a session that has ended opens sign-in. Returns a
 * function that stops it.
 */
export function renewOnActivity(): () => void {
  // The session was just checked when the UI opened.
  let last = Date.now();
  let attempt = 0;
  const onActivity = () => {
    const now = Date.now();
    if (signingOut || now - last < RENEW_INTERVAL_MS) return;
    last = now;
    const mine = ++attempt;
    checkSession(true).catch(() => {
      // The server is unreachable; the next activity tries again, unless a
      // later renewal has started since.
      if (mine === attempt) last = 0;
    });
  };
  const options = { capture: true, passive: true };
  window.addEventListener("pointerdown", onActivity, options);
  window.addEventListener("keydown", onActivity, options);
  return () => {
    window.removeEventListener("pointerdown", onActivity, options);
    window.removeEventListener("keydown", onActivity, options);
  };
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
  signingOut = false;
  needsLogin.set(false);
}
