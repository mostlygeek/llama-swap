import { embeddings } from "./embeddingsApi";
import { THEME_PHRASES } from "./embeddingSpecies";

const cache = new Map<string, Promise<number[][]>>();

/** The model's embeddings of THEME_PHRASES, requested once per model and page load. */
export function themeEmbeddings(model: string): Promise<number[][]> {
  let themes = cache.get(model);
  if (!themes) {
    // Shared between callers, so one of them going away must not abort it.
    themes = embeddings(model, THEME_PHRASES, new AbortController().signal).then(({ data }) => {
      const vectors = [...(data ?? [])].sort((a, b) => a.index - b.index).map((entry) => entry.embedding);
      if (vectors.length !== THEME_PHRASES.length || !vectors.every(Array.isArray)) {
        throw new Error("The model did not embed every theme");
      }
      return vectors;
    });
    themes.catch(() => cache.delete(model));
    cache.set(model, themes);
  }
  return themes;
}
