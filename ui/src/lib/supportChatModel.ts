import type { ToolDefinition } from "./chatApi";
import type { ChatMessage, InflightRequestEntry, Model } from "./types";

function modelIDs(model: Model): Set<string> {
  return new Set([model.id, ...(model.aliases ?? [])]);
}

export function chooseLoadedToolModel(available: Model[], runtime: Model[], selected: string): string | undefined {
  const toolModels = available.filter((model) => model.capabilities?.function_calling);
  const loaded = toolModels.filter((model) => {
    const ids = modelIDs(model);
    return runtime.some((running) => running.state === "ready" && (ids.has(running.id) || modelIDs(running).has(model.id)));
  });
  const current = loaded.find((model) => model.id === selected || model.aliases?.includes(selected));
  return current?.id ?? loaded[0]?.id;
}

export function hasInFlightModelRequest(
  model: string,
  available: Model[],
  requests: InflightRequestEntry[],
): boolean {
  const known = available.find((candidate) => candidate.id === model || candidate.aliases?.includes(model));
  const ids = known ? modelIDs(known) : new Set([model]);
  return requests.some((request) => ids.has(request.model) || (!!request.requested_model && ids.has(request.requested_model)));
}

function estimateTokens(value: unknown): number {
  return Math.ceil(JSON.stringify(value).length / 4);
}

/** Keep complete recent user turns inside a conservative input budget. */
export function trimSupportHistory(
  messages: ChatMessage[],
  contextLength: number | undefined,
  tools: ToolDefinition[],
): ChatMessage[] {
  if (!Number.isFinite(contextLength) || !contextLength || contextLength < 1) return messages;
  const system = messages.filter((message) => message.role === "system");
  const conversation = messages.filter((message) => message.role !== "system");
  const turns: ChatMessage[][] = [];
  for (const message of conversation) {
    if (message.role === "user" || turns.length === 0) turns.push([]);
    turns[turns.length - 1].push(message);
  }

  const budget = Math.floor(contextLength * 0.75);
  const fixedTokens = estimateTokens({ system, tools });
  while (turns.length > 1 && fixedTokens + estimateTokens(turns) > budget) turns.shift();
  return [...system, ...turns.flat()];
}
