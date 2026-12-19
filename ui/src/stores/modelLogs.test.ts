import { writable, type Writable } from "svelte/store";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const apiFetch = vi.fn<(path: string, init?: RequestInit) => Promise<Response>>();
vi.mock("../lib/uiAuth", () => ({
  apiFetch: (path: string, init?: RequestInit) => apiFetch(path, init),
  loginRequired: writable(false),
}));

const { RECONNECT_DELAY_MS, streamModelLog } = await import("./modelLogs");
const loginRequired = (await import("../lib/uiAuth")).loginRequired as unknown as Writable<boolean>;

// stream returns a response whose body sends chunks, then ends unless kept
// open.
function stream(chunks: string[], keepOpen = false): Response {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const c of chunks) controller.enqueue(new TextEncoder().encode(c));
      if (!keepOpen) controller.close();
    },
  });
  return new Response(body, { status: 200 });
}

describe("streamModelLog", () => {
  beforeEach(() => {
    apiFetch.mockReset();
    loginRequired.set(false);
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  });
  afterEach(() => vi.useRealTimers());

  it("reopens a stream the server ended while the view is open, starting from the history", async () => {
    apiFetch.mockResolvedValueOnce(stream(["first\n"])).mockResolvedValueOnce(stream(["history\n", "second\n"], true));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("m1").subscribe((v) => seen.push(v));

    await vi.waitFor(() => expect(seen.at(-1)).toBe("first\n"));
    expect(apiFetch).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    await vi.waitFor(() => expect(seen.at(-1)).toBe("history\nsecond\n"));
    expect(apiFetch).toHaveBeenCalledTimes(2);
    expect(apiFetch.mock.calls[1]?.[0]).toBe("/logs/stream/m1");
    unsubscribe();
  });

  it("clears what was shown when the reopened stream has no history", async () => {
    apiFetch.mockResolvedValueOnce(stream(["old process\n"])).mockResolvedValueOnce(stream([], true));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("m1").subscribe((v) => seen.push(v));
    await vi.waitFor(() => expect(seen.at(-1)).toBe("old process\n"));
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    await vi.waitFor(() => expect(apiFetch).toHaveBeenCalledTimes(2));
    await vi.waitFor(() => expect(seen.at(-1)).toBe(""));
    unsubscribe();
  });

  it("retries a failure that isn't about the session", async () => {
    apiFetch.mockResolvedValueOnce(new Response(null, { status: 502 })).mockResolvedValueOnce(stream(["back\n"], true));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("m1").subscribe((v) => seen.push(v));
    await vi.waitFor(() => expect(seen.at(-1)).toBe("Failed to load logs (HTTP 502)\n"));
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS);
    await vi.waitFor(() => expect(seen.at(-1)).toBe("back\n"));
    unsubscribe();
  });

  it("doesn't retry a request that can't succeed, such as a peer model with no local logs", async () => {
    apiFetch.mockResolvedValue(new Response(null, { status: 400 }));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("peer/m1").subscribe((v) => seen.push(v));
    await vi.waitFor(() => expect(seen.at(-1)).toBe("Failed to load logs (HTTP 400)\n"));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(apiFetch).toHaveBeenCalledTimes(1);
    unsubscribe();
  });

  it("doesn't keep a listener per retry", async () => {
    const add = vi.spyOn(AbortSignal.prototype, "addEventListener");
    const remove = vi.spyOn(AbortSignal.prototype, "removeEventListener");
    try {
      apiFetch.mockResolvedValue(new Response(null, { status: 502 }));
      const unsubscribe = streamModelLog("m1").subscribe(() => {});
      for (let i = 0; i < 5; i++) await vi.advanceTimersByTimeAsync(5000);
      expect(apiFetch.mock.calls.length).toBeGreaterThanOrEqual(5);
      expect(add.mock.calls.length - remove.mock.calls.length).toBeLessThanOrEqual(1); // the wait in progress
      unsubscribe();
    } finally {
      add.mockRestore();
      remove.mockRestore();
    }
  });

  it("stops on a refused request, and starts again after sign-in", async () => {
    apiFetch.mockResolvedValueOnce(new Response(null, { status: 401 })).mockResolvedValueOnce(stream(["signed in\n"], true));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("m1").subscribe((v) => seen.push(v));
    await vi.waitFor(() => expect(seen.at(-1)).toBe("Failed to load logs (HTTP 401)\n"));
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS * 3);
    expect(apiFetch).toHaveBeenCalledTimes(1);

    loginRequired.set(true);
    loginRequired.set(false);
    await vi.waitFor(() => expect(seen.at(-1)).toBe("signed in\n"));
    expect(apiFetch).toHaveBeenCalledTimes(2);
    unsubscribe();
  });

  it("doesn't reopen once the view has closed", async () => {
    apiFetch.mockResolvedValue(stream(["first\n"]));
    const seen: string[] = [];
    const unsubscribe = streamModelLog("m1").subscribe((v) => seen.push(v));
    await vi.waitFor(() => expect(seen.at(-1)).toBe("first\n"));
    unsubscribe();
    await vi.advanceTimersByTimeAsync(RECONNECT_DELAY_MS * 3);
    expect(apiFetch).toHaveBeenCalledTimes(1);
  });
});
