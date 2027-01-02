---
title: Startup preloading and hooks
summary: Load selected models at startup and run hooks around lifecycle events.
category: guides
tags: [startup, preload, hooks, operations]
config_keys: [hooks, models.*.ttl]
updated: 2026-08-28
---

# Startup preloading and hooks

Use startup hooks when an external action must run as llama-swap starts, and
preload only models your machine can keep resident. A model with `ttl: 0` stays
loaded after it has been requested; preloading does not make an incompatible
model fit in memory. `hooks.on_startup.preload` takes model IDs or aliases, not
group names; an unknown name fails the configuration load.

```yaml
models:
  llama-8b:
    cmd: llama-server --port ${PORT} -m /models/llama-8b.gguf
    aliases:
      - llama

hooks:
  on_startup:
    preload:
      - llama # an alias of llama-8b; the ID llama-8b works too
```

Keep hook commands fast and observable. A failing hook or a model that cannot
become healthy should be diagnosed in logs before adding retries.
