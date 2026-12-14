export interface SSEChat {
  reasoning: string;
  content: string;
}

export function parseSSEChat(text: string): SSEChat {
  const result: SSEChat = { reasoning: "", content: "" };
  for (const line of text.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed || !trimmed.startsWith("data: ")) continue;
    const data = trimmed.slice(6);
    if (data === "[DONE]") continue;
    try {
      const parsed = JSON.parse(data);
      const delta = parsed.choices?.[0]?.delta;
      if (delta?.content) result.content += delta.content;
      // Some upstreams (e.g. vLLM) emit the same reasoning delta under both keys.
      const reasoning = delta?.reasoning_content || delta?.reasoning;
      if (reasoning) result.reasoning += reasoning;
    } catch {
      // skip unparseable lines
    }
  }
  return result;
}
