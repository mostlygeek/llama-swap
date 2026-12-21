// signin gate — fork port of upstream's SessionGate.svelte for the vanilla
// UI. When the auth chain requires a sign-in (401/403 from any API call),
// the app is replaced by a minimal API-key form; on success the page
// reloads into the signed-in UI.

import { checkSession, onLoginRequired, signIn, renewOnActivity, acceptSession } from "../uiAuth.js";

export function initSessionGate(startApp) {
  let gateMounted = false;
  let stopRenew = undefined;
  let appStarted = false;

  // Any API request refused by the auth chain opens the gate. Wrapping
  // window.fetch once keeps every existing call site (raw fetch("/api/…"))
  // working without per-call plumbing.
  const rawFetch = window.fetch.bind(window);
  window.fetch = async (input, init) => {
    const response = await rawFetch(input, init);
    if (gateMounted) return response;
    const url = typeof input === "string" ? input : input?.url ?? "";
    if ((url.startsWith("/api/") || url.startsWith("/v1/") || url.startsWith("/upstream/")) &&
        (response.status === 401 || response.status === 403)) {
      mountGate();
    }
    return response;
  };

  const start = () => {
    if (appStarted) return;
    appStarted = true;
    if (stopRenew) { stopRenew(); stopRenew = undefined; }
    unmountGate();
    acceptSession();
    startApp();
  };

  onLoginRequired((required) => {
    if (!required) { start(); return; }
    mountGate();
  });

  // Probe the session on load; renewing on load counts as activity.
  checkSession().then((response) => {
    if (response.ok) start();
    else mountGate();
  }).catch(() => mountGate());

  function mountGate() {
    if (gateMounted) return;
    gateMounted = true;
    stopRenew = renewOnActivity();

    const app = document.getElementById("app");
    const gate = document.createElement("div");
    gate.className = "signin-gate";
    gate.innerHTML = `
      <form class="signin-card" autocomplete="on">
        <h1 class="signin-title">llama-swap</h1>
        <p class="signin-sub">Sign in with an API key.</p>
        <input class="signin-input" type="password" name="apikey" placeholder="API key"
               autocomplete="current-password" autofocus required />
        <button class="btn signin-btn" type="submit">Sign in</button>
        <p class="signin-error" hidden></p>
      </form>`;
    const form = gate.querySelector("form");
    const input = gate.querySelector(".signin-input");
    const errorEl = gate.querySelector(".signin-error");
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      errorEl.hidden = true;
      const response = await signIn(input.value.trim());
      if (response && !response.ok) {
        errorEl.textContent = response.status === 401 || response.status === 403
          ? "That key was not accepted."
          : `Sign-in failed (HTTP ${response.status}).`;
        errorEl.hidden = false;
        input.select();
      }
    });
    app.replaceChildren(gate);
    input.focus();
  }

  function unmountGate() {
    if (!gateMounted) return;
    gateMounted = false;
    const app = document.getElementById("app");
    app.replaceChildren();
  }
}
