import { writable, type Writable } from "svelte/store";
import type { APIEventEnvelope, LogData, LogSource } from "../lib/types";
import { connectServerEvents } from "../lib/serverEvents";

const LOG_LENGTH_LIMIT = 1024 * 100; /* 100KB of log data */

export const proxyLogs = writable<string>("");
export const upstreamLogs = writable<string>("");
export const httpLogs = writable<string>("");

const logStores: Record<LogSource, Writable<string>> = {
  proxy: proxyLogs,
  upstream: upstreamLogs,
  http: httpLogs,
};

function appendLog(newData: string, store: Writable<string>): void {
  store.update((prev) => {
    const updatedLog = prev + newData;
    return updatedLog.length > LOG_LENGTH_LIMIT ? updatedLog.slice(-LOG_LENGTH_LIMIT) : updatedLog;
  });
}

export function handleLogEventMessage(data: string): void {
  const message = JSON.parse(data) as APIEventEnvelope;
  if (message.type !== "logData") return;
  const logData = JSON.parse(message.data) as LogData;
  const store = logStores[logData.source];
  if (store) appendLog(logData.data, store);
}

/**
 * Stream the given log sources from GET /api/events/logs into their stores
 * (proxyLogs, upstreamLogs, httpLogs). The server sends each stream's history
 * first, so the stores are cleared whenever the connection (re)opens. The
 * connection retries with backoff until the returned function is called,
 * which closes it and clears the stores.
 */
export function connectLogStreams(sources: LogSource[]): () => void {
  const query = new URLSearchParams();
  for (const source of sources) query.append("stream", source);
  const url = `/api/events/logs?${query}`;
  const clear = () => sources.forEach((source) => logStores[source].set(""));

  const close = connectServerEvents(url, clear, (data) => {
    try {
      handleLogEventMessage(data);
    } catch (err) {
      console.error(data, err);
    }
  });

  return () => {
    close();
    clear();
  };
}
