import { createContext } from "svelte";
import { manager, managerKeyPath, ManagerError } from "./manager";

export const [useManagerSession, provideManagerSession] = createContext<ManagerSession>();

export abstract class ManagerSession {
  private key = "";
  private session = new AbortController();
  login = $state(false);
  disabled = $state(false);
  error = $state("");
  notice = $state("");
  loading = $state(false);
  protected api<T>(path: string, data?: object) {
    return manager<T>(this.key, path, data, this.session.signal);
  }

  protected abstract refresh(): Promise<void>;
  protected get signal() {
    return this.session.signal;
  }
  protected restore(prompt: boolean) {
    const saved = sessionStorage.getItem(managerKeyPath);
    if (saved || prompt) void this.connect(saved ?? "");
  }
  private timer?: ReturnType<typeof setTimeout>;
  protected watchTasks(active: () => boolean, poll: () => Promise<void>) {
    if (this.timer !== undefined || !active()) return;
    const signal = this.signal;
    let pollError = "";
    const schedule = () => {
      if (signal.aborted) return;
      this.timer = active() ? setTimeout(tick, 1000) : undefined;
    };
    const tick = async () => {
      try {
        if (!this.loading && active()) await poll();
        // A poll that works again clears the error the failed one showed.
        if (pollError && this.error === pollError) this.error = "";
        pollError = "";
      } catch (error) {
        if (!signal.aborted) {
          this.fail(error);
          pollError = this.error;
        }
      } finally {
        schedule();
      }
    };
    schedule();
  }
  dispose() {
    clearTimeout(this.timer);
    this.timer = undefined;
    this.session.abort();
  }
  lock() {
    this.dispose();
    this.session = new AbortController();
    sessionStorage.removeItem(managerKeyPath);
    this.key = this.error = this.notice = "";
    this.login = true;
  }
  protected fail(e: unknown) {
    if (e instanceof ManagerError && [401, 403].includes(e.status)) {
      const wrong = !!this.key;
      this.lock();
      this.disabled = e.status === 403;
      this.login = !this.disabled;
      this.error = this.disabled
        ? "Access denied. Check the request origin, modelManager.enabled and modelManager.apiKeys."
        : wrong
          ? "Invalid or expired manager key."
          : "";
    } else this.error = e instanceof Error ? e.message : "Connection failed.";
  }

  protected async run(action: () => Promise<void>) {
    if (this.loading) return;
    const signal = this.session.signal;
    this.error = this.notice = "";
    this.loading = true;
    try {
      await action();
    } catch (e) {
      if (!signal.aborted) this.fail(e);
    } finally {
      this.loading = false;
    }
  }

  connect(input: string) {
    return this.run(async () => {
      this.key = input.trim();
      await this.refresh();
      sessionStorage.setItem(managerKeyPath, this.key);
      this.login = this.disabled = false;
    });
  }
}
