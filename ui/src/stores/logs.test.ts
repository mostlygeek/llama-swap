import { get } from "svelte/store";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { connectLogStreams, handleLogEventMessage, httpLogs, proxyLogs, upstreamLogs } from "./logs";

function logMessage(source: string, data: string): string {
  return JSON.stringify({ type: "logData", data: JSON.stringify({ source, data }) });
}

const fetchEvents = vi.fn<typeof fetch>();

beforeEach(() => {
  fetchEvents.mockReset();
  vi.stubGlobal("fetch", fetchEvents);
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  proxyLogs.set("");
  upstreamLogs.set("");
  httpLogs.set("");
});

describe("log streams", () => {
  it("routes log data to the store for its source", () => {
    handleLogEventMessage(logMessage("proxy", "p1\n"));
    handleLogEventMessage(logMessage("upstream", "u1\n"));
    handleLogEventMessage(logMessage("http", "h1\n"));
    handleLogEventMessage(logMessage("http", "h2\n"));

    expect(get(proxyLogs)).toBe("p1\n");
    expect(get(upstreamLogs)).toBe("u1\n");
    expect(get(httpLogs)).toBe("h1\nh2\n");
  });

  it("keeps only the newest 100KB of a stream", () => {
    handleLogEventMessage(logMessage("http", "a".repeat(100 * 1024)));
    handleLogEventMessage(logMessage("http", "END"));

    const log = get(httpLogs);
    expect(log.length).toBe(100 * 1024);
    expect(log.endsWith("END")).toBe(true);
  });

  it("connects only to the requested streams and clears them on close", async () => {
    const stream = new TransformStream<Uint8Array>();
    const writer = stream.writable.getWriter();
    const encoder = new TextEncoder();
    fetchEvents.mockResolvedValue(new Response(stream.readable, {
      headers: { "Content-Type": "text/event-stream" },
    }));

    upstreamLogs.set("untouched");
    proxyLogs.set("stale");
    const close = connectLogStreams(["proxy", "http"]);
    expect(fetchEvents).toHaveBeenCalledWith(
      "/api/events/logs?stream=proxy&stream=http",
      expect.any(Object),
    );

    await writer.write(encoder.encode("event:message\r\ndata:"));
    expect(get(proxyLogs)).toBe("");
    await writer.write(encoder.encode(logMessage("proxy", "fresh") + "\r\n\r\n"));
    await vi.waitFor(() => expect(get(proxyLogs)).toBe("fresh"));

    close();
    expect(fetchEvents.mock.calls[0]?.[1]?.signal?.aborted).toBe(true);
    expect(get(proxyLogs)).toBe("");
    expect(get(upstreamLogs)).toBe("untouched");
    await writer.close();
  });

  it("reconnects after an error until closed", async () => {
    vi.useFakeTimers();
    fetchEvents.mockRejectedValue(new Error("disconnected"));
    const close = connectLogStreams(["upstream"]);
    expect(fetchEvents).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(1000);
    expect(fetchEvents).toHaveBeenCalledTimes(2);

    close();
    await vi.advanceTimersByTimeAsync(10000);
    expect(fetchEvents).toHaveBeenCalledTimes(2);
  });
});
