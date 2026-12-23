import type { VideoGenerationRequest, VideoJob } from "./types";
import { playgroundSessionHeaders } from "./playgroundSession";
import { apiFetch } from "./uiAuth";

export const VIDEO_POLL_MS = 2_000;
/** Failed status requests in a row before giving up on a job. */
const MAX_POLL_FAILURES = 5;
export const VIDEO_DELETE_TIMEOUT_MS = 30_000;

/** The job no longer exists, usually because its model was stopped. */
export class VideoNotFoundError extends Error {
  constructor() {
    super("The video no longer exists. Its model was probably stopped before it was downloaded.");
    this.name = "VideoNotFoundError";
  }
}

async function request(path: string, init: RequestInit): Promise<Response> {
  const response = await apiFetch(`/v1/videos${path}`, {
    ...init,
    headers: { ...init.headers, ...playgroundSessionHeaders },
  });
  if (response.ok) return response;
  if (path && response.status === 404) throw new VideoNotFoundError();
  throw new Error(`Video API error: ${response.status} - ${await response.text()}`);
}

/** Resolves once the model is loaded and has accepted the job. */
export async function createVideo(body: VideoGenerationRequest, signal?: AbortSignal): Promise<VideoJob> {
  const response = await request("", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  return response.json();
}

/** Cancels a running job, or deletes a finished one. */
export async function deleteVideo(id: string): Promise<void> {
  const deadline = new AbortController();
  const timer = setTimeout(
    () => deadline.abort(new Error("The server did not confirm that the video was deleted.")),
    VIDEO_DELETE_TIMEOUT_MS
  );
  try {
    await request(`/${encodeURIComponent(id)}`, { method: "DELETE", signal: deadline.signal });
  } finally {
    clearTimeout(timer);
  }
}

/** Downloading also tells llama-swap that it may swap the model out. */
export async function downloadVideo(id: string, signal?: AbortSignal): Promise<Blob> {
  const response = await request(`/${encodeURIComponent(id)}/content`, { signal });
  return response.blob();
}

/** Polls a job until it completes. Rejects when it fails or disappears. */
export async function waitForVideo(
  id: string,
  onUpdate: (job: VideoJob) => void,
  signal: AbortSignal
): Promise<void> {
  let failures = 0;
  while (true) {
    let job: VideoJob | undefined;
    try {
      const response = await request(`/${encodeURIComponent(id)}`, { signal, cache: "no-store" });
      job = await response.json() as VideoJob;
      failures = 0;
    } catch (error) {
      signal.throwIfAborted();
      if (error instanceof VideoNotFoundError || ++failures >= MAX_POLL_FAILURES) throw error;
    }
    if (job) {
      onUpdate(job);
      if (job.status === "completed") return;
      if (job.status !== "queued" && job.status !== "in_progress") {
        throw new Error(job.error?.message || `Video generation ended as ${job.status}`);
      }
    }
    await sleep(VIDEO_POLL_MS, signal);
  }
}

function sleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const abort = () => {
      clearTimeout(timer);
      reject(signal.reason);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", abort);
      resolve();
    }, ms);
    signal.addEventListener("abort", abort, { once: true });
  });
}
