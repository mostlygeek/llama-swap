---
title: Native server API prefixes
summary: Route native vLLM, llama.cpp and other HTTP endpoints by model or an explicit default, with the normal managed lifecycle.
category: guides
tags: [passthrough, native-api, vllm, llamacpp, routing]
config_keys: [models.*.serverPassthroughPrefix, models.*.proxy, apiKeys, maxRequestBodyMB]
updated: 2026-11-29
---

# Native server API prefixes

Set `serverPassthroughPrefix` on managed models to expose the inference server's
own HTTP API. Prefixes are labels you choose, not automatic engine detection:

```yaml
models:
  model-a:
    cmd: inference-server --port ${PORT}
    proxy: http://127.0.0.1:${PORT}
    serverPassthroughPrefix: "vllm:default"
  model-b:
    cmd: inference-server --port ${PORT}
    proxy: http://127.0.0.1:${PORT}
    serverPassthroughPrefix: vllm
  model-c:
    cmd: inference-server --port ${PORT}
    proxy: http://127.0.0.1:${PORT}
    serverPassthroughPrefix: "llamacpp:default"
```

Use `/vllm/v1` or `/llamacpp/v1` as a client's base URL. For example,
`POST /vllm/tokenize` and `POST /vllm/v1/tokenize` reach the chosen server as
`/tokenize` and `/v1/tokenize`. Both detokenization variants work the same way
when supported upstream. HTTP methods are not restricted to OpenAI endpoints.

The proxy inspects `model` in the query, JSON objects, URL-encoded forms and
multipart fields, and the model in `/v1/models/<model>`. JSON without a
Content-Type is inspected without changing its header. A registered alias
selects its model. Explicit unknown models return 404; models belonging to
another prefix and conflicting identifiers return 400. Duplicate JSON `model`
fields are rejected. An explicit model never falls back to the default.

Requests with no identifiable model use the model marked `:default` for that
prefix. More than one default is a configuration error. No default is required
if every request names a model; a model-less request then returns 400. Invalid
prefixes and collisions with existing API, UI or management routes are rejected.

All methods, including native reads and deletes, use the normal scheduler,
automatic startup, swapping, concurrency, TTL and shutdown behavior. A native
`/vllm/health` or `/vllm/v1/models` request can therefore start the default
model. Use unprefixed `/health` and `/v1/models` for non-loading router reads.
Paused inference rejects prefixed requests too. Client authentication applies
before routing. Streaming, websocket upgrades and cancellation use the existing
process proxy; no synthetic loading SSE is inserted into native responses.

Native request and response bodies remain upstream-owned. As with the existing
`/upstream/<model>/...` passthrough, profile redirection and request-body filters
are not applied. The selected server must recognize the supplied model name.
Unknown body media types pass through using query/path routing or the default.
The configured request-body size limit still applies.

`/vllm/v1/models` returns the native server's catalog, not llama-swap's synthesized
catalog or capability overrides. Unprefixed OpenAI-compatible routes,
`/upstream/<model>/...`, `/api/...`, `/running`, `/metrics` and the UI retain their
existing behavior. Routes are opt-in; an unconfigured prefix remains a 404.
