---
title: Client compatibility and loading feedback
summary: Let clients discover models and handle loading responses instead of treating a swap as a failure.
category: guides
tags: [clients, loading, models, api]
config_keys: [includeAliasesInList, sendLoadingState, models.*.aliases, models.*.unlisted]
updated: 2026-12-28
---

# Client compatibility and loading feedback

Clients should read `/v1/models` before choosing a model and be prepared for a
request to wait while llama-swap loads it. Set `sendLoadingState: true` when a
client can display a loading response rather than timing out or retrying
blindly. `includeAliasesInList` also exposes configured aliases in model lists.

```yaml
sendLoadingState: true
includeAliasesInList: true
```

This changes feedback, not loading speed. Keep the client timeout longer than
the model's startup time and use a client that understands the selected API.

Each alias must be unique and must differ from every local model ID. Alias
names are trimmed before validation: surrounding spaces are ignored, and an
empty alias or aliases that collide after trimming (for example `chat` next to
`" chat "`) fail to load.

```yaml
models:
  local-chat:
    cmd: llama-server --port ${PORT} -m /models/chat.gguf
    aliases: [chat]
```

If you add a model named `chat`, the config fails to load. Rename or remove
the `chat` alias on `local-chat`. Clients can always use the model ID directly.

`unlisted: true` hides only the model's own ID, not its aliases. With
`includeAliasesInList` on, a client sees the aliases while the model ID stays
out of `/v1/models`. This suits a router whose own ID has no usable preset.

```yaml
includeAliasesInList: true
models:
  router:
    unlisted: true
    cmd: llama-server --port ${PORT} --models-preset models.ini
    aliases: [gemma-4-e4b, lfm2-2.6b]
```

With `includeAliasesInList` off, nothing for the unlisted model is listed.
