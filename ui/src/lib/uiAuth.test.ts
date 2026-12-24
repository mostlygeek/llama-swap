import { get } from "svelte/store";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { RENEW_INTERVAL_MS, SESSION_REQUEST_TIMEOUT_MS, acceptSession, apiFetch, checkSession, loginRequired, renewOnActivity, signOut, signedIn } from "./uiAuth";
import { incognito } from "../stores/incognito";

const fetchMock = vi.fn<typeof fetch>();

beforeEach(() => {
  fetchMock.mockReset();
  vi.stubGlobal("fetch", fetchMock);
  vi.stubGlobal("window", { location: { pathname: "/prefix/ui/" } });
  acceptSession();
});

afterEach(() => vi.unstubAllGlobals());

describe("UI session checks", () => {
  it.each([401, 403])("keeps an API %i local when the session is valid", async (status) => {
    const denial = new Response(null, { status });
    fetchMock.mockResolvedValueOnce(denial).mockResolvedValueOnce(new Response(null, { status: 204 }));

    await expect(apiFetch("/v1/models", { headers: { "X-Session-ID": "abc" } })).resolves.toBe(denial);

    const [path, init] = fetchMock.mock.calls[0]!;
    expect(path).toBe("/prefix/v1/models");
    expect(new Headers(init?.headers).get("X-Session-ID")).toBe("abc");
    expect(new Headers(init?.headers).get("X-Llama-Swap-UI")).toBe("1");
    expect(fetchMock.mock.calls[1]?.[0]).toBe("/prefix/api/ui/session");
    expect(get(loginRequired)).toBe(false);
  });

  it("shares the probe and opens sign-in when the server rejects the session", async () => {
    fetchMock
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 403 }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }));

    await Promise.all([apiFetch("/v1/models"), apiFetch("/api/events")]);
    expect(fetchMock).toHaveBeenCalledTimes(3);
    expect(get(loginRequired)).toBe(true);
  });

  it("preserves the API error when the session check fails to reach the server", async () => {
    const denial = new Response(null, { status: 401 });
    fetchMock.mockResolvedValueOnce(denial).mockRejectedValueOnce(new TypeError("network error"));

    await expect(apiFetch("/v1/models")).resolves.toBe(denial);
    expect(get(loginRequired)).toBe(false);
  });

  it("cancels one caller while the shared session probe stays pending", async () => {
    const controller = new AbortController();
    let resolve!: (response: Response) => void;
    const promise = new Promise<Response>((done) => { resolve = done; });
    fetchMock
      .mockResolvedValueOnce(new Response(null, { status: 401 }))
      .mockResolvedValueOnce(new Response(null, { status: 403 }))
      .mockReturnValueOnce(promise);

    const canceled = apiFetch("/v1/audio/speech", { signal: controller.signal });
    const surviving = apiFetch("/api/events");
    const assertion = expect(canceled).rejects.toMatchObject({ name: "AbortError" });
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    controller.abort();
    await assertion;

    expect(fetchMock.mock.calls[2]?.[1]?.signal).toBeUndefined();
    expect(get(loginRequired)).toBe(false);
    resolve(new Response(null, { status: 401 }));
    await expect(surviving).resolves.toHaveProperty("status", 403);
    expect(get(loginRequired)).toBe(true);
  });

  it("ignores an old probe after successful reauthentication", async () => {
    let finishProbe!: (response: Response) => void;
    const pending = new Promise<Response>((resolve) => { finishProbe = resolve; });
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 401 })).mockReturnValueOnce(pending);

    const request = apiFetch("/v1/models");
    await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    acceptSession();
    finishProbe(new Response(null, { status: 401 }));
    await request;
    expect(get(loginRequired)).toBe(false);
  });
});

describe("incognito", () => {
  afterEach(() => incognito.set(false));

  it("asks not to capture inference requests only while on", async () => {
    fetchMock.mockImplementation(async () => new Response(null, { status: 200 }));
    const sent = (i: number) => new Headers(fetchMock.mock.calls[i]?.[1]?.headers).get("X-Llama-Swap-No-Capture");

    await apiFetch("/v1/chat/completions", { method: "POST" });
    incognito.set(true);
    await apiFetch("/v1/chat/completions", { method: "POST" });
    await apiFetch("/sdapi/v1/txt2img", { method: "POST" });
    await apiFetch("/upstream/m/completion", { method: "POST" });
    await apiFetch("/api/metrics/activity");
    await apiFetch("/sdcpp/v1/vid_gen", { method: "POST" });

    expect(sent(0)).toBeNull();
    expect(sent(1)).toBe("true");
    expect(sent(2)).toBe("true");
    expect(sent(3)).toBe("true");
    expect(sent(4)).toBeNull();
    expect(sent(5)).toBe("true");
  });
});

describe("UI session lifetime", () => {
  it("knows it has a session to end only when the probe says so", async () => {
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 204, headers: { "X-Llama-Swap-Session": "1" } }));
    await checkSession();
    expect(get(signedIn)).toBe(true);

    fetchMock.mockResolvedValueOnce(new Response(null, { status: 204 }));
    await checkSession();
    expect(get(signedIn)).toBe(false);
  });

  it("keeps knowing it is signed in through a failure that is not about the session", async () => {
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 204, headers: { "X-Llama-Swap-Session": "1" } }));
    await checkSession();
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 502 }));
    await checkSession();
    expect(get(signedIn)).toBe(true);

    fetchMock.mockResolvedValueOnce(new Response(null, { status: 401 }));
    await checkSession();
    expect(get(signedIn)).toBe(false);
  });

  it("drops a sign-in prompt that a renewal answered after made unnecessary", async () => {
    let answerRenewal!: (r: Response) => void;
    fetchMock
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { answerRenewal = resolve; }))
      .mockResolvedValueOnce(new Response(null, { status: 401 }));
    const renewal = checkSession(true);
    await checkSession(); // the old cookie, refused meanwhile
    expect(get(loginRequired)).toBe(true);
    answerRenewal(new Response(null, { status: 204, headers: { "X-Llama-Swap-Session": "1" } }));
    await renewal;
    expect(get(loginRequired)).toBe(false);
  });

  it("ignores a refusal of the cookie a renewal answered first has replaced", async () => {
    let answerRenewal!: (r: Response) => void;
    let answerProbe!: (r: Response) => void;
    fetchMock
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { answerRenewal = resolve; }))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { answerProbe = resolve; }));
    const renewal = checkSession(true);
    const probe = checkSession(); // sent with the old cookie
    answerRenewal(new Response(null, { status: 204, headers: { "X-Llama-Swap-Session": "1" } }));
    await renewal;
    answerProbe(new Response(null, { status: 401 }));
    await probe;
    expect(get(loginRequired)).toBe(false);
    expect(get(signedIn)).toBe(true);

    fetchMock.mockResolvedValueOnce(new Response(null, { status: 401 }));
    await checkSession(); // sent after the renewal: a real refusal
    expect(get(loginRequired)).toBe(true);
  });

  it("asks to renew only when told to, never after a refused request", async () => {
    const renews = (call: number) => new Headers(fetchMock.mock.calls[call]?.[1]?.headers).get("X-Llama-Swap-Renew");
    fetchMock.mockResolvedValue(new Response(null, { status: 204 }));
    await checkSession(true);
    expect(renews(0)).toBe("1");
    await checkSession();
    expect(renews(1)).toBeNull();

    fetchMock.mockReset();
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 403 })).mockResolvedValueOnce(new Response(null, { status: 204 }));
    await apiFetch("/v1/models");
    expect(fetchMock.mock.calls[1]?.[0]).toBe("/prefix/api/ui/session");
    expect(renews(1)).toBeNull();
  });

  it("signs out with DELETE, then reloads the page", async () => {
    const reload = vi.fn();
    vi.stubGlobal("window", { location: { pathname: "/prefix/ui/", reload } });
    fetchMock.mockImplementationOnce(async () => {
      expect(reload).not.toHaveBeenCalled();
      return new Response(null, { status: 204 });
    });
    await expect(signOut()).resolves.toBeUndefined();
    const [path, init] = fetchMock.mock.calls[0]!;
    expect(path).toBe("/prefix/api/ui/session");
    expect(init?.method).toBe("DELETE");
    expect(reload).toHaveBeenCalledOnce();
  });

  it("stays on the page and says why when signing out fails", async () => {
    const reload = vi.fn();
    vi.stubGlobal("window", { location: { pathname: "/prefix/ui/", reload } });
    fetchMock.mockRejectedValueOnce(new TypeError("Failed to fetch"));
    await expect(signOut()).resolves.toBe("Could not reach llama-swap to sign out.");
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 403 }));
    await expect(signOut()).resolves.toBe("Sign-out failed (HTTP 403).");
    expect(reload).not.toHaveBeenCalled();
  });

  it("waits for a renewal the sign-out press started, and starts none while signing out", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const listeners = new Map<string, () => void>();
    const reload = vi.fn();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    let answerRenewal!: (r: Response) => void;
    fetchMock
      .mockImplementationOnce(() => new Promise<Response>((resolve) => { answerRenewal = resolve; }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      // Pressing sign-out a minute after the last renewal starts one first.
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!();
      const signingOut = signOut();
      await new Promise((r) => setTimeout(r, 0));
      expect(fetchMock).toHaveBeenCalledTimes(1);

      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("keydown")!();
      expect(fetchMock).toHaveBeenCalledTimes(1); // no renewal while signing out

      answerRenewal(new Response(null, { status: 204, headers: { "X-Llama-Swap-Session": "1" } }));
      await expect(signingOut).resolves.toBeUndefined();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(fetchMock.mock.calls[1]?.[1]?.method).toBe("DELETE");
      expect(reload).toHaveBeenCalledOnce();
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("waits for every renewal in flight, not just the latest", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const listeners = new Map<string, () => void>();
    const reload = vi.fn();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    const answers: ((r: Response) => void)[] = [];
    fetchMock
      .mockImplementationOnce(() => new Promise<Response>((resolve) => answers.push(resolve)))
      .mockImplementationOnce(() => new Promise<Response>((resolve) => answers.push(resolve)))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!(); // a slow renewal
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!(); // a later one, answered first
      answers[1]!(new Response(null, { status: 204 }));
      const signingOut = signOut();
      await new Promise((r) => setTimeout(r, 0));
      expect(fetchMock).toHaveBeenCalledTimes(2);

      answers[0]!(new Response(null, { status: 204 }));
      await expect(signingOut).resolves.toBeUndefined();
      expect(fetchMock.mock.calls[2]?.[1]?.method).toBe("DELETE");
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("cancels a renewal that never answers at its deadline, then signs out", async () => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    const listeners = new Map<string, () => void>();
    const reload = vi.fn();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    let renewalSignal: AbortSignal | undefined;
    fetchMock
      .mockImplementationOnce((_, init) => new Promise<Response>((_, reject) => {
        renewalSignal = init?.signal ?? undefined;
        renewalSignal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!(); // never answered
      const signingOut = signOut();
      await vi.advanceTimersByTimeAsync(SESSION_REQUEST_TIMEOUT_MS - 1);
      expect(fetchMock).toHaveBeenCalledTimes(1); // no DELETE while it could still land
      await vi.advanceTimersByTimeAsync(1);
      await expect(signingOut).resolves.toBeUndefined();
      expect(renewalSignal?.aborted).toBe(true);
      expect(fetchMock.mock.calls[1]?.[1]?.method).toBe("DELETE");
      expect(reload).toHaveBeenCalledOnce();
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("renews again after signing in once more", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const listeners = new Map<string, () => void>();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload: vi.fn() },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    fetchMock.mockResolvedValue(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      await expect(signOut()).resolves.toBeUndefined();
      acceptSession();
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(new Headers(fetchMock.mock.calls[1]?.[1]?.headers).get("X-Llama-Swap-Renew")).toBe("1");
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("reports a DELETE that isn't answered in time as unconfirmed, and can try again", async () => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout"] });
    const reload = vi.fn();
    vi.stubGlobal("window", { location: { pathname: "/prefix/ui/", reload } });
    fetchMock
      .mockImplementationOnce((_, init) => new Promise<Response>((_, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }));
    try {
      const first = signOut();
      expect(signOut()).toBe(first); // a second press joins the first
      await vi.advanceTimersByTimeAsync(SESSION_REQUEST_TIMEOUT_MS);
      await expect(first).resolves.toBe("llama-swap didn't confirm the sign-out. Try again.");
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(reload).not.toHaveBeenCalled();

      await expect(signOut()).resolves.toBeUndefined();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(reload).toHaveBeenCalledOnce();
    } finally {
      vi.useRealTimers();
    }
  });

  it("doesn't let a late failure undo the throttle of a newer renewal", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const listeners = new Map<string, () => void>();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload: vi.fn() },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    let failFirst!: (e: Error) => void;
    fetchMock
      .mockImplementationOnce(() => new Promise<Response>((_, reject) => { failFirst = reject; }))
      .mockResolvedValue(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!(); // stalls
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!(); // the newer renewal
      failFirst(new TypeError("Failed to fetch"));
      await new Promise((r) => setTimeout(r, 0));
      listeners.get("keydown")!(); // seconds after the newer one
      expect(fetchMock).toHaveBeenCalledTimes(2);
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("renews again after a sign-out that failed", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    const listeners = new Map<string, () => void>();
    vi.stubGlobal("window", {
      location: { pathname: "/prefix/ui/", reload: vi.fn() },
      addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
      removeEventListener: (type: string) => listeners.delete(type),
    });
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 500 })).mockResolvedValue(new Response(null, { status: 204 }));
    const stop = renewOnActivity();
    try {
      await expect(signOut()).resolves.toBe("Sign-out failed (HTTP 500).");
      vi.setSystemTime(Date.now() + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!();
      expect(fetchMock).toHaveBeenCalledTimes(2);
      expect(new Headers(fetchMock.mock.calls[1]?.[1]?.headers).get("X-Llama-Swap-Renew")).toBe("1");
    } finally {
      stop();
      vi.useRealTimers();
    }
  });

  it("probes on a click or key press at most once a minute, until stopped", () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(1_800_000_000_000);
      const listeners = new Map<string, () => void>();
      vi.stubGlobal("window", {
        location: { pathname: "/prefix/ui/" },
        addEventListener: (type: string, fn: () => void) => listeners.set(type, fn),
        removeEventListener: (type: string) => listeners.delete(type),
      });
      fetchMock.mockResolvedValue(new Response(null, { status: 204 }));

      const stop = renewOnActivity();
      listeners.get("pointerdown")!();
      expect(fetchMock).not.toHaveBeenCalled(); // the UI just checked on load

      vi.setSystemTime(1_800_000_000_000 + RENEW_INTERVAL_MS);
      listeners.get("pointerdown")!();
      listeners.get("keydown")!();
      expect(fetchMock).toHaveBeenCalledTimes(1);
      expect(fetchMock.mock.calls[0]?.[0]).toBe("/prefix/api/ui/session");
      expect(new Headers(fetchMock.mock.calls[0]?.[1]?.headers).get("X-Llama-Swap-Renew")).toBe("1");

      vi.setSystemTime(1_800_000_000_000 + 2 * RENEW_INTERVAL_MS);
      listeners.get("keydown")!();
      expect(fetchMock).toHaveBeenCalledTimes(2);

      stop();
      expect(listeners.size).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });
});
