import { beforeEach, describe, expect, it, vi } from "vitest";
import type { VideoJob } from "./types";
import { apiFetch } from "./uiAuth";
import {
  buildSdcppRequest,
  cancelSdcppVideo,
  createSdcppVideo,
  fetchSdcppCapabilities,
  sdcppDefault,
  waitForSdcppVideo,
} from "./sdcppVideo";
import { VideoNotFoundError } from "./videoApi";

vi.mock("./uiAuth", () => ({ apiFetch: vi.fn() }));
const fetchMock = vi.mocked(apiFetch);
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const signal = new AbortController().signal;

describe("buildSdcppRequest", () => {
  it("leaves everything but the preview to the server", () => {
    expect(buildSdcppRequest("m", "p", {})).toEqual({ model: "m", prompt: "p", preview: "proj" });
    expect(buildSdcppRequest("m", "p", { preview: "none" })).toMatchObject({ preview: "none" });
  });

  it("nests settings by path and keeps zero and false", () => {
    expect(buildSdcppRequest("m", "p", {
      width: 864,
      negative_prompt: "blur",
      "sample_params.sample_steps": 8,
      "sample_params.guidance.txt_cfg": 0,
      "sample_params.custom_sigmas": "1, 0.5,0",
      "vae_tiling_params.enabled": false,
    })).toEqual({
      model: "m",
      prompt: "p",
      preview: "proj",
      width: 864,
      negative_prompt: "blur",
      sample_params: { sample_steps: 8, guidance: { txt_cfg: 0 }, custom_sigmas: [1, 0.5, 0] },
      vae_tiling_params: { enabled: false },
    });
  });

  it("sends a single file as a string and several as a list", () => {
    const file = { name: "a.png", data: "data:image/png;base64,AA==" };
    const lora = { path: "a.gguf", multiplier: 0.8, is_high_noise: true };
    expect(buildSdcppRequest("m", "p", {}, { init_image: [file], ref_images: [file], end_image: [] }, [lora])).toEqual({
      model: "m",
      prompt: "p",
      preview: "proj",
      init_image: file.data,
      ref_images: [file.data],
      lora: [lora],
    });
  });

  it("names the setting that is not a number", () => {
    expect(() => buildSdcppRequest("m", "p", { "sample_params.custom_sigmas": "1, x" })).toThrow('custom_sigmas: "x"');
  });
});

describe("sd-server video API", () => {
  beforeEach(() => fetchMock.mockReset());

  it("reads defaults from the capabilities of a model", async () => {
    fetchMock.mockResolvedValueOnce(json({
      defaults_by_mode: { vid_gen: { width: 864, sample_params: { eta: null, guidance: { txt_cfg: 1.2000000476837158 } }, scm_policy_dynamic: true } },
    }));
    const capabilities = await fetchSdcppCapabilities("a/b");
    expect(fetchMock.mock.calls[0][0]).toBe("/sdcpp/v1/capabilities?model=a%2Fb");
    expect(sdcppDefault(capabilities, "width")).toBe("864");
    expect(sdcppDefault(capabilities, "sample_params.guidance.txt_cfg")).toBe("1.2");
    expect(sdcppDefault(capabilities, "scm_policy_dynamic")).toBe("on");
    expect(sdcppDefault(capabilities, "sample_params.eta")).toBeUndefined();
    expect(sdcppDefault(null, "sample_params.eta")).toBeUndefined();
    expect(sdcppDefault(null, "preview")).toBe("proj");
  });

  it("creates a job, follows it and returns the video in its status", async () => {
    vi.useFakeTimers();
    fetchMock
      .mockResolvedValueOnce(json({ id: "job_1", status: "queued" }, 202))
      .mockResolvedValueOnce(json({ id: "job_1", status: "generating", progress: { stage: "sampling", completed: 7, total: 28 }, preview: { b64_json: "AA==" } }))
      .mockResolvedValueOnce(json({ id: "job_1", status: "generating", progress: { stage: "vae_decode", completed: 1, total: 4 } }))
      .mockResolvedValueOnce(json({ id: "job_1", status: "completed", result: { b64_json: btoa("webm"), mime_type: "video/webm" } }));
    expect(await createSdcppVideo({ model: "m", prompt: "p" })).toMatchObject({ id: "job_1", status: "queued" });

    const seen: VideoJob[] = [];
    const done = waitForSdcppVideo("job_1", (job) => seen.push(job), signal);
    await vi.runAllTimersAsync();
    const video = await done;
    vi.useRealTimers();
    expect(video.type).toBe("video/webm");
    expect(await video.text()).toBe("webm");
    expect(seen[0]).toMatchObject({ status: "in_progress", stage: "sampling", progress: 25, preview: "data:image/png;base64,AA==" });
    expect(seen[1]).toMatchObject({ stage: "vae decode", progress: undefined });
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual(["/sdcpp/v1/vid_gen", ...Array(3).fill("/sdcpp/v1/jobs/job_1")]);
  });

  it("reports a failed job and one the server discarded", async () => {
    fetchMock.mockResolvedValueOnce(json({ id: "j", status: "failed", error: { message: "out of memory" } }));
    await expect(waitForSdcppVideo("j", () => {}, signal)).rejects.toThrow("out of memory");
    fetchMock.mockResolvedValueOnce(json({ error: "job expired" }, 410));
    await expect(waitForSdcppVideo("j", () => {}, signal)).rejects.toBeInstanceOf(VideoNotFoundError);
  });

  it("reads the whole answer to a cancel", async () => {
    const response = json({ id: "j", status: "completed", result: { b64_json: "AA==" } });
    fetchMock.mockResolvedValueOnce(response);
    await cancelSdcppVideo("j", signal);
    expect(fetchMock.mock.calls[0]).toMatchObject(["/sdcpp/v1/jobs/j/cancel", { method: "POST" }]);
    expect(response.bodyUsed).toBe(true);
  });
});
