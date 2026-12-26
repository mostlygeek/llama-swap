import type { VideoGenerationRequest, GenerationJob } from "./types";
import { playgroundSessionHeaders } from "./playgroundSession";
import { apiFetch } from "./uiAuth";

export const GENERATION_POLL_MS = 2_000;
/** Failed status requests in a row before giving up on a job. */
const MAX_POLL_FAILURES = 5;
export const GENERATION_DELETE_TIMEOUT_MS = 30_000;

/** The job no longer exists, usually because its model was stopped. */
export class GenerationJobNotFoundError extends Error {
  constructor() {
    super("The generation job no longer exists. Its model may have stopped.");
    this.name = "GenerationJobNotFoundError";
  }
}

/** Set aboutJob for a path with a job ID in it, which may no longer exist. */
export async function generationRequest(path: string, init: RequestInit, aboutJob = false): Promise<Response> {
  const response = await apiFetch(path, {
    ...init,
    headers: { ...init.headers, ...playgroundSessionHeaders },
  });
  if (response.ok) return response;
  if (aboutJob && (response.status === 404 || response.status === 410)) throw new GenerationJobNotFoundError();
  throw new Error(`Generation API error: ${response.status} - ${await response.text()}`);
}

const jobPath = (id: string) => `/v1/videos/${encodeURIComponent(id)}`;

/** Resolves once the model is loaded and has accepted the job. */
export async function createVideo(body: VideoGenerationRequest, signal?: AbortSignal): Promise<GenerationJob> {
  const response = await generationRequest("/v1/videos", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  return response.json();
}

/** Cancels a running job, or deletes a finished one. */
export function deleteVideo(id: string): Promise<void> {
  return withDeleteTimeout(async (signal) => {
    await generationRequest(jobPath(id), { method: "DELETE", signal }, true);
  });
}

export async function withDeleteTimeout(remove: (signal: AbortSignal) => Promise<void>): Promise<void> {
  const deadline = new AbortController();
  const timer = setTimeout(
    () => deadline.abort(new Error("The server did not confirm that the job was discarded.")),
    GENERATION_DELETE_TIMEOUT_MS
  );
  try {
    await remove(deadline.signal);
  } catch (err) {
    // An expired job is already gone. Keep other failures visible for retry.
    if (!(err instanceof GenerationJobNotFoundError)) throw err;
  } finally {
    clearTimeout(timer);
  }
}

/** Downloading also tells llama-swap that it may swap the model out. */
export async function downloadVideo(id: string, signal?: AbortSignal): Promise<Blob> {
  const response = await generationRequest(`${jobPath(id)}/content`, { signal }, true);
  return response.blob();
}

/** Polls a job until it completes. Rejects when it fails or disappears. */
export async function waitForVideo(
  id: string,
  onUpdate: (job: GenerationJob) => void,
  signal: AbortSignal
): Promise<void> {
  await pollGenerationJob(async () => {
    const response = await generationRequest(jobPath(id), { signal, cache: "no-store" }, true);
    return await response.json() as GenerationJob;
  }, onUpdate, signal);
}

/** Calls read until it returns a completed job, and returns that. */
export async function pollGenerationJob<T extends GenerationJob>(
  read: () => Promise<T>,
  onUpdate: (job: GenerationJob) => void,
  signal: AbortSignal
): Promise<T> {
  let failures = 0;
  while (true) {
    let job: T | undefined;
    try {
      job = await read();
      failures = 0;
    } catch (error) {
      signal.throwIfAborted();
      if (error instanceof GenerationJobNotFoundError || ++failures >= MAX_POLL_FAILURES) throw error;
    }
    if (job) {
      onUpdate(job);
      if (job.status === "completed") return job;
      if (job.status !== "queued" && job.status !== "in_progress") {
        throw new Error(job.error?.message || `Generation ended as ${job.status}`);
      }
    }
    await sleep(GENERATION_POLL_MS, signal);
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
