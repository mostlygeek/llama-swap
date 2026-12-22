// App bootstrap. Replaces App.svelte + main.ts.
import { Header } from "./components/header.js";
import { startRouter } from "./router.js";
import { enableAPIEvents, fetchVersionInfo } from "./api.js";
import {
  initScreenWidth,
  initSystemThemeListener,
  isDarkMode,
  appTitle,
  connectionState,
} from "./theme.js";
import { PlaygroundPage } from "./pages/playground.js";
import { ModelsPage } from "./pages/models.js";
import { ModelDetailPage } from "./pages/modelDetail.js";
import { LogsPage } from "./pages/logs.js";
import { ActivityPage } from "./pages/activity.js";
import { PerformancePage } from "./pages/performance.js";
import { HardwarePage } from "./pages/hardware.js";
import { SettingsPage } from "./pages/settings.js";
import { TailcatPage } from "./pages/tailcat.js";
import { StatsPage } from "./pages/stats.js";
import { FleetPage } from "./pages/fleet.js";
import { currentPath } from "./router.js";
import { initSessionGate } from "./signinGate.js";
import { apiFetch, onLoginRequired, renewOnActivity } from "./uiAuth.js";

// /models/:id resolves the trailing segment as the model id.
function modelIdFromRoute() {
  const path = currentPath.get();
  return path.startsWith("/models/") ? decodeURIComponent(path.slice("/models/".length)) : "";
}

const routes = {
  "/": PlaygroundPage,
  "/models": ModelsPage,
  "/models/:id": () => ModelDetailPage(modelIdFromRoute),
  "/logs": LogsPage,
  "/activity": ActivityPage,
  "/performance": PerformancePage,
  "/hardware": HardwarePage,
  "/tailcat": TailcatPage,
  "/settings": SettingsPage,
  "/stats": StatsPage,
  "/fleet": FleetPage,
};

// data-theme attribute effect (App.svelte $effect)
isDarkMode.subscribe((dark) => {
  document.documentElement.setAttribute("data-theme", dark ? "dark" : "light");
});

// document.title with connection icon (App.svelte $effect)
function updateTitle() {
  const cs = connectionState.get();
  const icon = cs === "connecting" ? "\u{1F7E1}" : cs === "connected" ? "\u{1F7E2}" : "\u{1F534}";
  document.title = `${icon} ${appTitle.get()}`;
}
connectionState.subscribe(updateTitle);
appTitle.subscribe(updateTitle);

function boot() {
  initSessionGate(startApp);
}

function startApp() {
  const app = document.getElementById("app");

  const shell = document.createElement("div");
  shell.className = "app-shell";

  const header = Header();
  shell.appendChild(header.el);

  const main = document.createElement("main");
  main.className = "app-main";

  const playgroundContainer = document.createElement("div");
  playgroundContainer.className = "route-host";
  const routeContainer = document.createElement("div");
  routeContainer.className = "route-host";

  main.appendChild(playgroundContainer);
  main.appendChild(routeContainer);
  shell.appendChild(main);
  app.appendChild(shell);

  startRouter({
    routes,
    playgroundFactory: PlaygroundPage,
    playgroundContainer,
    routeContainer,
  });

  initScreenWidth();
  initSystemThemeListener();
  enableAPIEvents(true);
  renewOnActivity();
  fetchVersionInfo().catch((err) => console.error(err));
}

boot();
