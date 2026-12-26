import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { apiFetch } from "./uiAuth";
import { createVideo, deleteVideo, downloadVideo, GenerationJobNotFoundError, GENERATION_DELETE_TIMEOUT_MS, GENERATION_POLL_MS, waitForVideo } from "./videoApi";

vi.mock("./uiAuth", () => ({ apiFetch: vi.fn() }));
const fetchMock = vi.mocked(apiFetch);

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const job = (status: string, extra = {}) => json({ id: "video_1", status, progress: 0, ...extra });

describe("videoApi", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    fetchMock.mockReset();
  });
  afterEach(() => vi.useRealTimers());

  it("sends the request as JSON", async () => {
    fetchMock.mockResolvedValueOnce(job("queued"));
    const created = await createVideo({ model: "m", prompt: "p", size: "832x480", seconds: "4" });
    expect(created.id).toBe("video_1");
    const [path, init] = fetchMock.mock.calls[0];
    expect(path).toBe("/v1/videos");
    expect(JSON.parse(init!.body as string)).toEqual({ model: "m", prompt: "p", size: "832x480", seconds: "4" });
    expect(new Headers(init!.headers).get("X-Session-ID")).toMatch(/^lspg-/);
  });

  it("reports a refused create with the server's message", async () => {
    fetchMock.mockResolvedValueOnce(json({ error: { message: "no local model" } }, 404));
    await expect(createVideo({ model: "m", prompt: "p" })).rejects.toThrow("404");
  });

  it("polls until the job completes", async () => {
    fetchMock
      .mockResolvedValueOnce(job("queued"))
      .mockResolvedValueOnce(job("in_progress", { progress: 40 }))
      .mockResolvedValueOnce(job("completed", { progress: 100 }));
    const seen: string[] = [];
    const done = waitForVideo("video_1", (j) => seen.push(`${j.status} ${j.progress}`), new AbortController().signal);
    await vi.advanceTimersByTimeAsync(GENERATION_POLL_MS * 2);
    await done;
    expect(seen).toEqual(["queued 0", "in_progress 40", "completed 100"]);
  });

  it("rejects with the reason a job failed", async () => {
    fetchMock.mockResolvedValueOnce(job("failed", { error: { code: "x", message: "out of memory" } }));
    await expect(waitForVideo("video_1", () => {}, new AbortController().signal)).rejects.toThrow("out of memory");
  });

  it("survives a few failed polls but not a missing job", async () => {
    fetchMock
      .mockRejectedValueOnce(new TypeError("network"))
      .mockResolvedValueOnce(json({}, 502))
      .mockResolvedValueOnce(json({}, 404));
    const done = expect(waitForVideo("video_1", () => {}, new AbortController().signal)).rejects.toBeInstanceOf(GenerationJobNotFoundError);
    await vi.advanceTimersByTimeAsync(GENERATION_POLL_MS * 2);
    await done;
    expect(fetchMock).toHaveBeenCalledTimes(3);
  });

  it("gives up when polls keep failing", async () => {
    fetchMock.mockImplementation(async () => json({}, 502));
    const done = expect(waitForVideo("video_1", () => {}, new AbortController().signal)).rejects.toThrow("502");
    await vi.advanceTimersByTimeAsync(GENERATION_POLL_MS * 10);
    await done;
    expect(fetchMock).toHaveBeenCalledTimes(5);
  });

  it("stops waiting when aborted", async () => {
    fetchMock.mockImplementation(async () => job("queued"));
    const controller = new AbortController();
    const done = expect(waitForVideo("video_1", () => {}, controller.signal)).rejects.toMatchObject({ name: "AbortError" });
    await vi.advanceTimersByTimeAsync(10);
    controller.abort();
    await done;
    await vi.advanceTimersByTimeAsync(GENERATION_POLL_MS * 3);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("gives up on a delete that is never answered", async () => {
    fetchMock.mockImplementation((_path, init) => new Promise((_resolve, reject) => {
      init!.signal!.addEventListener("abort", () => reject(init!.signal!.reason));
    }));
    const done = expect(deleteVideo("video_1")).rejects.toThrow("did not confirm");
    await vi.advanceTimersByTimeAsync(GENERATION_DELETE_TIMEOUT_MS);
    await done;
  });

  it("downloads and deletes by id", async () => {
    fetchMock.mockResolvedValueOnce(new Response("mp4")).mockResolvedValueOnce(json({ deleted: true }));
    expect((await downloadVideo("a/b")).size).toBe(3);
    await deleteVideo("a/b");
    expect(fetchMock.mock.calls.map(([path, init]) => [path, init?.method])).toEqual([
      ["/v1/videos/a%2Fb/content", undefined],
      ["/v1/videos/a%2Fb", "DELETE"],
    ]);
  });
});
