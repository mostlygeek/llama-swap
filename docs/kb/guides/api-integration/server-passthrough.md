---
title: Native server API prefixes
summary: Scope llama-swap's model API to one server namespace and forward additional native HTTP endpoints.
category: guides
tags: [passthrough, native-api, vllm, llamacpp, routing]
config_keys: [models.*.serverPassthroughPrefix, models.*.proxy, apiKeys, maxRequestBodyMB]
updated: 2026-11-29
---

# Native server API prefixes

Set `serverPassthroughPrefix` on managed models to group them under a client API
base URL. You choose the labels, independent of automatic engine detection.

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

Use `/vllm/v1` or `/llamacpp/v1` as a client's base URL. Standard routes such as
`/vllm/v1/chat/completions` run through llama-swap's normal pipeline, including
model aliases, request filters, `useModelName`, and usage reporting. The
selected model must belong to the prefix, including after any profile or
selector rewrite. Send the model as you would to the unprefixed API.

`GET /vllm/v1/models` and `GET /vllm/models` return the usual llama-swap catalog
restricted to listed models registered under `vllm`. They retain capability
overrides and honor `includeAliasesInList`. Listing works without a default and
does not load a model. For a backend's own catalog, use
`/upstream/<model>/v1/models`.

Other routes forward to the selected model's backend. For example,
`POST /vllm/tokenize` and `POST /vllm/v1/tokenize` reach the chosen server as
`/tokenize` and `/v1/tokenize`. Both detokenization variants work the same way
when supported upstream. HTTP methods are not restricted to OpenAI endpoints.

For native requests, the proxy inspects `model` in the query, JSON objects,
URL-encoded forms and multipart fields, and the model in `/v1/models/<model>`.
JSON without a Content-Type is inspected without changing its header.
An explicit model goes through the active profile's pins, selectors and alias
resolution, like a standard request. Both the requested model, if registered,
and the resolved target must belong to the prefix. The proxy forwards the
identifier as `useModelName` if configured, or the target's canonical ID
otherwise. Unknown or disabled names return 404. Models outside the prefix
and conflicting identifiers return 400. Duplicate JSON `model` fields are
rejected. An explicit model never falls back to the default.

Requests with no identifiable model use the model marked `:default` for that
prefix. More than one default is a configuration error. No default is required
if every request names a model; a model-less request then returns 400. Invalid
prefixes and collisions with existing API, UI or management routes are rejected.

Native requests use the normal scheduler, automatic startup, swapping,
concurrency, TTL and shutdown behavior. For example, `/vllm/health` or
`/llamacpp/slots` can start the default model. A prefixed GET to
`/props?autoload=false` uses llama-swap's existing observation guard and
returns 409 when the selected model is unloaded. Unprefixed `/health` is a
non-loading router check.
Paused inference rejects prefixed requests too. Client authentication applies
before routing. Streaming, websocket upgrades and cancellation use the existing
process proxy; no synthetic loading SSE is inserted into native responses.

Native request and response schemas remain upstream-owned. Native requests
skip request-body filters. Model-less requests go to the namespace's default
without adding a `model` field or applying a pin.

On prefixed routes, known model fields in JSON, SSE and NDJSON responses show
the name requested by the client, or the default model ID when none was
requested. Only exact matches to a known upstream name are replaced in these
fields. Content, tool arguments, and other strings pass through. Opaque formats,
WebSocket frames, and bodies too large to inspect are passed through as received.
Use `/upstream/<model>/...` for the original upstream response names.
Unknown body media types pass through using query/path routing or the default.
The configured request-body size limit still applies.

Routes are opt-in. An unconfigured prefix returns 404.
