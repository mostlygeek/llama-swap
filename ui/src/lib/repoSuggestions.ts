import type { Hit, Repo } from "./manager";

export function repoEmptyMessage(repo: Repo, filter: string): string {
  if (!repo.quants?.length) return "This repository has no GGUF files";
  return filter ? "No GGUF files match the filter" : "No GGUF files are visible";
}

export async function ggufSuggestions(
  repo: string,
  api: <T>(path: string) => Promise<T>,
): Promise<Hit[]> {
  try {
    const model = repo.split("/").at(-1) ?? repo;
    const hits = (await api<Hit[]>("search?" + new URLSearchParams({ q: `${model} GGUF`, sort: "downloads" }))) ?? [];
    const results: Hit[] = [];
    for (const hit of hits) {
      if (hit.id === repo || results.some((result) => result.id === hit.id)) continue;
      try {
        const info = await api<Repo>("repo?" + new URLSearchParams({ repo: hit.id }));
        if (info.quants?.some((q) => q.files.some((file) => file.toLowerCase().endsWith(".gguf")))) results.push(hit);
      } catch {
        // A repository can disappear or become private after search.
      }
      if (results.length === 5) break;
    }
    return results;
  } catch {
    return [];
  }
}
