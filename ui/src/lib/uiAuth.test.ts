import { get } from "svelte/store";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { acceptSession, apiFetch, loginRequired } from "./uiAuth";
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

    expect(sent(0)).toBeNull();
    expect(sent(1)).toBe("true");
    expect(sent(2)).toBe("true");
    expect(sent(3)).toBe("true");
    expect(sent(4)).toBeNull();
  });
});
