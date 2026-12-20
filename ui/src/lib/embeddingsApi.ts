import { playgroundSessionHeaders } from "./playgroundSession";
import { apiFetch } from "./uiAuth";

export interface EmbeddingEntry {
  index: number;
  embedding: number[];
  object: string;
}

export interface EmbeddingsResponse {
  model: string;
  object: string;
  data: EmbeddingEntry[];
  usage: { prompt_tokens: number; total_tokens: number };
}

export async function embeddings(
  model: string,
  input: string | string[],
  signal: AbortSignal
): Promise<EmbeddingsResponse> {
  const response = await apiFetch("/v1/embeddings", {
    method: "POST",
    headers: { "Content-Type": "application/json", ...playgroundSessionHeaders },
    body: JSON.stringify({ model, input }),
    signal,
  });
  if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
  return response.json();
}
