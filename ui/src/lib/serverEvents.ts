import { apiFetch, loginRequired } from "./uiAuth";

function startServerEvents(
  path: string,
  open: () => void,
  message: (data: string) => void,
  disconnect?: () => void,
): () => void {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  let delay = 1000;

  async function connect() {
    const { signal } = controller;
    try {
      const response = await apiFetch(path, {
        headers: { Accept: "text/event-stream" },
        cache: "no-store",
        signal,
      });
      if (!response.ok || !response.body ||
          !response.headers.get("Content-Type")?.startsWith("text/event-stream")) {
        await response.body?.cancel();
        throw new Error(`Event stream returned HTTP ${response.status}`);
      }

      delay = 1000;
      if (signal.aborted) return;
      open();
      let buffer = "";
      const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
      try {
        while (!signal.aborted) {
          const { done, value } = await reader.read();
          if (done || signal.aborted) break;
          const blocks = (buffer + value).split(/\r?\n\r?\n/);
          buffer = blocks.pop() ?? "";
          for (const block of blocks) {
            const lines = block.split(/\r?\n/);
            const event = lines.find((line) => line.startsWith("event:"))?.slice(6).trim();
            if (event && event !== "message") continue;
            const data = lines.filter((line) => line.startsWith("data:"))
              .map((line) => line.slice(5).replace(/^ /, ""));
            if (data.length) message(data.join("\n"));
          }
        }
      } finally {
        reader.releaseLock();
      }
    } catch {
      // The connection can close during config reloads and network changes.
    }

    if (signal.aborted) return;
    disconnect?.();
    timer = setTimeout(connect, delay);
    delay = Math.min(delay * 2, 5000);
  }

  void connect();
  return () => {
    controller.abort();
    clearTimeout(timer);
  };
}

export function connectServerEvents(
  path: string,
  open: () => void,
  message: (data: string) => void,
  disconnect?: () => void,
): () => void {
  let stop: (() => void) | undefined;
  const unsubscribe = loginRequired.subscribe((required) => {
    if (required) {
      stop?.();
      stop = undefined;
      disconnect?.();
    } else {
      stop = startServerEvents(path, open, message, disconnect);
    }
  });
  return () => {
    unsubscribe();
    stop?.();
  };
}
