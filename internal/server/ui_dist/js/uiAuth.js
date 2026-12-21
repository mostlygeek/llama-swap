// uiAuth.js — fork port of upstream's ui/src/lib/uiAuth.ts (upstream #1506)
// for the hand-authored vanilla UI. Manages the browser sign-in session:
// probe/renew /api/ui/session, sign in with an API key, sign out, and flag
// requests so the auth chain can tell browser traffic from API traffic.

const sessionPath = "/api/ui/session";
const sessionHeader = "X-Llama-Swap-Session";
// Marks a probe that may renew the session: page loads, clicks and key
// presses. The probe after a refused request leaves it out, so requests the
// UI makes in the background never keep a session alive.
const renewHeader = "X-Llama-Swap-Renew";
const needsLoginSubs = new Set();
const signedInSubs = new Set();
let loginRequired = false;
// True while the UI runs on a browser session it can end, as opposed to no
// auth at all.
let sessionActive = false;

/** How often, at most, using the UI renews its browser session. */
export const RENEW_INTERVAL_MS = 60_000;
/** How long a renewal or sign-out may take before it is cancelled. */
export const SESSION_REQUEST_TIMEOUT_MS = 10_000;

let sessionRevision = 0;
let recheck;

function setLoginRequired(v) {
  if (loginRequired !== v) {
    loginRequired = v;
    needsLoginSubs.forEach((fn) => fn(v));
  }
}

function setSessionActive(v) {
  if (sessionActive !== v) {
    sessionActive = v;
    signedInSubs.forEach((fn) => fn(v));
  }
}

export function onLoginRequired(fn) {
  needsLoginSubs.add(fn);
  fn(loginRequired);
  return () => needsLoginSubs.delete(fn);
}

export function onSignedIn(fn) {
  signedInSubs.add(fn);
  fn(sessionActive);
  return () => signedInSubs.delete(fn);
}

export function isAuthRejection(response) {
  return response.status === 401 || response.status === 403;
}

/** Paths that reach a model, where a request may be captured. */
const inferencePrefixes = ["/v1/", "/sdapi/", "/upstream/"];

function fetchUI(path, init) {
  const headers = new Headers(init?.headers);
  headers.set("X-Llama-Swap-UI", "1");
  return fetch(path, { ...init, headers });
}

export async function apiFetch(path, init) {
  const revision = sessionRevision;
  const response = await fetchUI(path, init);
  if (revision === sessionRevision && isAuthRejection(response)) {
    await recheckSession(init?.signal);
  }
  return response;
}

async function recheckSession(signal) {
  signal?.throwIfAborted();
  const probe = (recheck ??= checkSession().then(
    () => {},
    () => {}, // Keep the original API response if the probe fails.
  ).finally(() => {
    if (recheck === probe) recheck = undefined;
  }));
  if (!signal) return probe;

  let abort;
  const canceled = new Promise((_, reject) => {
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

const renewals = new Set();
let signingOut = false;
let renewedSessions = 0;

/** Probes the browser session; with renew the server also extends it. */
export async function checkSession(renew = false) {
  const revision = sessionRevision;
  const renewedBefore = renewedSessions;
  const deadline = renew ? new AbortController() : undefined;
  const timer = renew && setTimeout(() => deadline.abort(), SESSION_REQUEST_TIMEOUT_MS);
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
  if (revision === sessionRevision && refused) setLoginRequired(true);
  if (revision === sessionRevision && (response.ok || refused)) {
    setSessionActive(response.ok && response.headers.get(sessionHeader) === "1");
  }
  if (renewed) setLoginRequired(false);
  return response;
}

let signOutAttempt;

export function signOut() {
  signOutAttempt ??= endSession().finally(() => {
    signOutAttempt = undefined;
  });
  return signOutAttempt;
}

async function endSession() {
  signingOut = true;
  await Promise.all(renewals);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), SESSION_REQUEST_TIMEOUT_MS);
  let response;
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

/** Sends the renew probe on activity, at most once a minute. */
export function renewOnActivity() {
  let last = Date.now();
  let attempt = 0;
  const onActivity = () => {
    const now = Date.now();
    if (signingOut || now - last < RENEW_INTERVAL_MS) return;
    last = now;
    const mine = ++attempt;
    checkSession(true).catch(() => {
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

export async function signIn(key) {
  const response = await fetchUI(sessionPath, {
    method: "POST",
    headers: { Authorization: `Bearer ${key}` },
  });
  return response.ok ? checkSession() : response;
}

export function acceptSession() {
  sessionRevision++;
  recheck = undefined;
  signingOut = false;
  setLoginRequired(false);
}
