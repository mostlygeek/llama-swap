import type { AudioTranscriptionResponse } from "./types";
import { playgroundRequestHeaders } from "./playgroundSession";
import { apiFetch } from "./uiAuth";

export async function transcribeAudio(
  model: string,
  file: File,
  signal?: AbortSignal
): Promise<AudioTranscriptionResponse> {
  const formData = new FormData();
  formData.append("file", file);
  formData.append("model", model);

  const response = await apiFetch("/v1/audio/transcriptions", {
    method: "POST",
    headers: playgroundRequestHeaders(),
    body: formData,
    signal,
  });

  if (!response.ok) {
    const errorText = await response.text();
    throw new Error(`Audio API error: ${response.status} - ${errorText}`);
  }

  return response.json();
}
