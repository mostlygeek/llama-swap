import { mergeRouting, mergeSettings } from "./managerDraft";
import { ManagerSession } from "./managerSession.svelte";
import { active, ManagerError, type StorageDevice, type StorageItem, type Task } from "./manager";
import { draftFrom, settingsFrom, validationError, type Draft, type SettingsResponse } from "./managerSettings";
import {
  modelsDirty,
  modelsError,
  modelsPayload,
  restoreRoutingPart,
  routerDirty,
  routerError,
  routerPayload,
  routingDraft,
  type RoutingDraft,
  type RoutingResponse,
} from "./managerRouting";

type Part = "models" | "router";

export class SettingsStore extends ManagerSession {
  response = $state.raw<SettingsResponse>();
  draft = $state<Draft>();
  task = $state<Task>();
  waiting = $derived(!!this.task && active(this.task));
  private saved = $derived(this.response && JSON.stringify(settingsFrom(draftFrom(this.response.settings))));
  dirty = $derived(!!this.draft && JSON.stringify(settingsFrom(this.draft)) !== this.saved);
  invalid = $derived(this.draft ? validationError(this.draft) : "");
  confirming = $state(false);
  routing = $state.raw<RoutingResponse>();
  routingDraft = $state<RoutingDraft>();
  private routingSaved = $derived(this.routing && routingDraft(this.routing));
  dirtyPart = $derived({
    models: !!this.routingDraft && !!this.routingSaved && modelsDirty(this.routingDraft, this.routingSaved),
    router: !!this.routingDraft && !!this.routingSaved && routerDirty(this.routingDraft, this.routingSaved),
  });
  invalidPart = $derived({
    models: this.routingDraft ? modelsError(this.routingDraft) : "",
    router: this.routingDraft ? routerError(this.routingDraft) : "",
  });
  confirmingPart = $state<Part | "">("");
  placementRuntime = $state.raw<RoutingResponse["placementRuntime"]>(null);
  placementRuntimeError = $state("");
  storageDevices = $state<StorageDevice[]>([]);
  storageItems = $state<StorageItem[]>([]);
  storageLoaded = $state(false);
  storageLoading = $state(false);
  storageError = $state("");
  storageTask = $state<Task>();
  storageTaskAction = $state<"scan" | "delete">();
  private storagePollTimer?: ReturnType<typeof setTimeout>;
  private placementRuntimePollTimer?: ReturnType<typeof setInterval>;
  private placementRuntimePolling = false;
  // Which card shows the error or notice of the last save.
  scope = $state<"settings" | Part>("settings");

  mount() {
    this.restore(false);
    return () => this.dispose();
  }

  startPlacementRuntimePolling() {
    if (this.placementRuntimePollTimer === undefined) {
      void this.refreshPlacementRuntime();
      this.placementRuntimePollTimer = setInterval(() => void this.refreshPlacementRuntime(), 5000);
    }
    return () => {
      clearInterval(this.placementRuntimePollTimer);
      this.placementRuntimePollTimer = undefined;
    };
  }

  async refreshPlacementRuntime() {
    if (!this.routing || this.placementRuntimePolling) return;
    this.placementRuntimePolling = true;
    const signal = this.signal;
    try {
      const routing = await this.api<RoutingResponse>("routing?suggest=gpu");
      if (!signal.aborted) {
        this.placementRuntime = routing.placementRuntime ?? null;
        this.placementRuntimeError = "";
      }
    } catch (error) {
      if (!signal.aborted) {
        this.placementRuntimeError = error instanceof Error ? error.message : "Could not refresh runtime GPU status.";
        if (error instanceof ManagerError && [401, 403].includes(error.status)) this.fail(error);
      }
    } finally {
      this.placementRuntimePolling = false;
    }
  }

  override lock() {
    super.lock();
    clearTimeout(this.storagePollTimer);
    this.storagePollTimer = undefined;
    clearInterval(this.placementRuntimePollTimer);
    this.placementRuntimePollTimer = undefined;
    this.response = this.draft = this.task = this.routing = this.routingDraft = undefined;
    this.placementRuntime = null;
    this.placementRuntimeError = "";
    this.confirming = false;
    this.confirmingPart = "";
    this.storageDevices = [];
    this.storageItems = [];
    this.storageLoaded = false;
    this.storageTask = undefined;
    this.storageTaskAction = undefined;
    this.login = false;
  }

  override dispose() {
    super.dispose();
    clearTimeout(this.storagePollTimer);
    this.storagePollTimer = undefined;
    clearInterval(this.placementRuntimePollTimer);
    this.placementRuntimePollTimer = undefined;
  }

  // After a completed save, a card whose unsaved edits conflict keeps its old
  // state, so its next save is refused as stale.
  private conflict = "";
  protected async refresh(saved?: Part | "settings" | "none") {
    const [response, routing] = await Promise.all([
      this.api<SettingsResponse>("settings"),
      this.api<RoutingResponse>("routing?suggest=gpu"),
    ]);
    if (response.configSha !== routing.configSha) throw new Error("Configuration changed during refresh. Please retry.");
    const keepConflict = (merge: () => void) => {
      try {
        merge();
        return "";
      } catch (e) {
        if (!saved || saved === "none") throw e;
        return e instanceof Error ? e.message : String(e);
      }
    };
    const next = routingDraft(routing);
    const routingConflict = keepConflict(() => {
      if (saved && this.routingDraft && this.routingSaved) mergeRouting(this.routingSaved, this.routingDraft, next, saved);
    });
    let draft = draftFrom(response.settings);
    const settingsConflict = keepConflict(() => {
      if (saved && saved !== "settings" && this.draft && this.response)
        draft = mergeSettings(draftFrom(this.response.settings), this.draft, draft);
    });
    if (!settingsConflict) {
      this.draft = draft;
      this.response = response;
    }
    if (!routingConflict) {
      this.routing = routing;
      this.routingDraft = next;
      this.placementRuntime = routing.placementRuntime ?? null;
    }
    this.conflict = settingsConflict || routingConflict;
    void this.loadStorage();
  }

  async loadStorage() {
    if (this.storageLoading) return;
    this.storageLoading = true;
    this.storageError = "";
    try {
      const [devices, items] = await Promise.all([
        this.api<{ devices: StorageDevice[] }>("storage"),
        this.api<{ items: StorageItem[] }>("storage/leftovers"),
      ]);
      this.storageDevices = devices.devices ?? [];
      this.storageItems = items.items ?? [];
      this.storageLoaded = true;
    } catch (error) {
      this.storageError = error instanceof Error ? error.message : "Could not load storage.";
      if (error instanceof ManagerError && [401, 403].includes(error.status)) this.fail(error);
    } finally {
      this.storageLoading = false;
    }
  }

  async findStorageDuplicates() {
    if (this.storageLoading) return;
    this.storageLoading = true;
    this.storageError = "";
    try {
      this.trackStorageTask(await this.api<Task>("storage/duplicates", {}), "scan");
    } catch (error) {
      this.storageError = error instanceof Error ? error.message : "Could not start duplicate scan.";
      if (error instanceof ManagerError && [401, 403].includes(error.status)) this.fail(error);
    } finally {
      this.storageLoading = false;
    }
  }

  async deleteStorage(identities: string[]) {
    if (!identities.length || this.storageLoading) return false;
    this.storageLoading = true;
    this.storageError = "";
    try {
      this.trackStorageTask(await this.api<Task>("storage/delete", { identities }), "delete");
      return true;
    } catch (error) {
      this.storageError = error instanceof Error ? error.message : "Could not start deletion.";
      if (error instanceof ManagerError && [401, 403].includes(error.status)) this.fail(error);
      return false;
    } finally {
      this.storageLoading = false;
    }
  }

  async cancelStorageTask() {
    if (!this.storageTask || !active(this.storageTask)) return;
    try {
      await this.api("tasks/" + encodeURIComponent(this.storageTask.id) + "/cancel", {});
      await this.pollStorageTask();
    } catch (error) {
      this.storageError = error instanceof Error ? error.message : "Could not cancel task.";
    }
  }

  private trackStorageTask(task: Task, action: "scan" | "delete") {
    this.storageTask = task;
    this.storageTaskAction = action;
    if (active(task)) this.scheduleStoragePoll();
    else queueMicrotask(() => void this.loadStorage());
  }

  private scheduleStoragePoll() {
    clearTimeout(this.storagePollTimer);
    this.storagePollTimer = setTimeout(() => void this.pollStorageTask(), 1000);
  }

  private async pollStorageTask() {
    const task = this.storageTask;
    if (!task || !active(task)) return;
    try {
      const tasks = await this.api<Task[]>("tasks");
      const current = tasks.find((item) => item.id === task.id);
      if (!current) {
        this.storageError = "The storage task is no longer available.";
        this.storageTask = undefined;
        return;
      }
      this.storageTask = current;
      if (active(current)) this.scheduleStoragePoll();
      else await this.loadStorage();
    } catch (error) {
      this.storageError = error instanceof Error ? error.message : "Could not update storage task.";
      if (error instanceof ManagerError && [401, 403].includes(error.status)) this.fail(error);
    }
  }

  // Discarding one card keeps the other card's unsaved edits.
  discardPart(part: Part) {
    if (!this.routingDraft || !this.routingSaved) return;
    restoreRoutingPart(this.routingDraft, this.routingSaved, part);
    this.error = this.notice = "";
  }

  savePart(part: Part) {
    this.confirmingPart = "";
    const d = this.routingDraft;
    if (!d || !this.routing || !this.routingSaved || !this.dirtyPart[part] || this.invalidPart[part] || this.waiting)
      return;
    const sha = this.routing.configSha;
    const payload = part === "models" ? modelsPayload(d, sha, this.routingSaved) : routerPayload(d, sha);
    this.scope = part;
    return this.run(() => this.submit("routing", payload));
  }

  discard() {
    if (this.response) this.draft = draftFrom(this.response.settings);
    this.error = this.notice = "";
  }

  save() {
    this.confirming = false;
    if (!this.dirty || this.invalid || this.waiting || !this.response || !this.draft) return;
    const payload = {
      configSha: this.response.configSha,
      settings: settingsFrom(this.draft),
    };
    this.scope = "settings";
    return this.run(() => this.submit("settings", payload));
  }

  private async submit(path: string, payload: object) {
    try {
      this.task = await this.api<Task>(path, payload);
    } catch (e) {
      if (!(e instanceof ManagerError && e.status === 409)) throw e;
      await this.refresh("none");
      this.error = "The configuration changed. Latest settings loaded. Review them before saving again.";
      return;
    }
    if (this.waiting) this.watchTasks(() => this.waiting, () => this.run(() => this.poll()));
    else await this.finish(this.task);
  }

  private async poll() {
    const list = await this.api<Task[]>("tasks");
    const task = list?.find((t) => t.id === this.task?.id);
    if (!task) {
      this.task = undefined;
      await this.refresh("none");
      this.error = "The task is no longer available. Review the current settings.";
      return;
    }
    this.task = task;
    if (!active(task)) await this.finish(task);
  }

  unloadAndContinue() {
    return this.run(async () => {
      const current = await this.api<RoutingResponse>("routing?suggest=gpu");
      const models = current.running ?? [];
      if (!models.length) { this.error = "No loaded models are blocking the config update."; return; }
      await this.api("unload-models", { models });
      this.routing = current;
      this.routingDraft = routingDraft(current);
      await this.poll();
    });
  }

  private async finish(task: Task) {
    await this.refresh(task.state === "done" ? this.scope : "none");
    const what = task.kind !== "routing" ? "Settings" : this.scope === "models" ? "Models and groups" : "Router";
    if (task.state === "done") {
      this.notice = what + " saved.";
      if (this.conflict) this.error = "Other unsaved edits conflict with a newer change: " + this.conflict;
    } else
      this.error =
        task.error ||
        task.message ||
        (task.state === "cancelled" ? what + " update cancelled." : what + " update failed.");
  }
}
