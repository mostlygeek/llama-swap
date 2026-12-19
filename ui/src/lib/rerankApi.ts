import { playgroundRequestHeaders } from "./playgroundSession";
import { apiFetch } from "./uiAuth";

export interface RerankResult {
  index: number;
  relevance_score: number;
}

export interface RerankResponse {
  model: string;
  object: string;
  usage: { prompt_tokens: number; total_tokens: number };
  results: RerankResult[];
}

export async function rerank(
  model: string,
  query: string,
  documents: string[],
  signal: AbortSignal
): Promise<RerankResponse> {
  const response = await apiFetch("/v1/rerank", {
    method: "POST",
    headers: { "Content-Type": "application/json", ...playgroundRequestHeaders() },
    body: JSON.stringify({ model, query, documents }),
    signal,
  });
  if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
  return response.json();
}
