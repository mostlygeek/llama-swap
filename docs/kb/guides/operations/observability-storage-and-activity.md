---
title: Observability, storage and Activity
summary: Use logs, metrics, captures and the Activity view to diagnose requests and retain useful history.
category: guides
tags: [operations, logs, metrics, activity, captures, stdout, http]
config_keys: [logLevel, logToStdout, metricsMaxInMemory, captureBuffer, toolStatsMaxRows]
updated: 2026-09-25
---

# Observability, storage and Activity

Use the Activity view for recent request timing and model events, logs for
process and proxy failures, and metrics for trends. `metricsMaxInMemory` and
`captureBuffer` bound retained in-memory data; increase them only when the
memory cost is acceptable. Request/response captures live only in the
in-memory `captureBuffer` (MB of zstd-compressed data, FIFO eviction) — as a
rule of thumb 100MB holds ~1000 recent 6K-token sequences. Captures pinned
from the Activity page are stored in the sqlite store and survive eviction
until explicitly deleted.

The Stats page also shows **Tools & MCP** statistics: which tools model
responses called most often, grouped by MCP server or provider, and which
files those calls targeted. Observations are extracted from metered chat
traffic and stored in the sqlite store with their own retention —
`toolStatsMaxRows` (rows, pruned at insert time, default 10000) —
independent of `metricsMaxInMemory`. Tool call *arguments* are never stored,
only a derived target path when one is recognisable.

```yaml
logLevel: debug
logToStdout: "proxy,http"
metricsMaxInMemory: 1000
captureBuffer: 100
```

## Log streams

llama-swap keeps three log streams. Each has its own tab on the UI's Logs page
and its own endpoint, `GET /logs/stream/<stream>`:

- `proxy`: llama-swap's own messages, such as model swaps, loading and errors.
- `upstream`: a copy of the upstream processes' stdout and stderr.
- `http`: one access log line per HTTP request (client, method, path, status,
  size, duration).

`logToStdout` chooses which streams are also written to stdout. It takes a
comma separated list such as `"proxy,http"` or `"upstream,http"`, or one of
`"both"` (every stream) and `"none"`. The default is `"proxy"`.

What goes wrong:

- HTTP access lines used to be part of the proxy log. With the default
  `"proxy"` they no longer reach stdout. Use `"proxy,http"` to keep them.
- A value outside the list, like `true` or `"proxy,debug"`, fails config
  loading.
- `logToStdout` is read at startup only. Restart llama-swap after changing it.

Do not put secrets in captures or debug logs. Reduce retention after diagnosing
an issue.
