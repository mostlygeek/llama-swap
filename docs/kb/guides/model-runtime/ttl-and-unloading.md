---
title: Automatic model unloading with ttl
summary: How ttl, globalTTL, unloadTimeout and Docker cmdStop interact, plus how to unload on demand or pause inference.
category: guides
tags: [ttl, unload, vram, memory, idle, docker, container, cmd-stop, windows, pause, resume, gaming]
config_keys: [globalTTL, unloadTimeout, models.*.ttl, models.*.unloadTimeout, models.*.cmdStop, models.*.compat.ignoreWebsockets]
updated: 2026-12-28
---

# Automatic model unloading with ttl

By default llama-swap keeps a model loaded until something else needs the GPU.
TTL frees the VRAM after a period of inactivity instead.

Docker needs one extra setting: use `cmdStop: docker stop ${MODEL_ID}` so an
unload stops the container, not only the local `docker run` client process.

## The two settings

```yaml
# global default, in seconds. 0 = never unload automatically
globalTTL: 0

models:
  qwen-coder:
    ttl: 300      # unload after 5 minutes idle
    cmd: llama-server --port ${PORT} -m /models/qwen.gguf
```

`models.*.ttl` values and what they mean:

| value | behaviour |
| --- | --- |
| `-1` (default) | inherit `globalTTL` |
| `0` | never unload automatically |
| `> 0` | unload after this many seconds of inactivity |

So `globalTTL: 600` with no per-model `ttl` unloads every model after 10
minutes idle. A model that should stay resident sets `ttl: 0` to opt out.

The timer measures **inactivity**, not lifetime — it resets on every request.
Websocket traffic is not a request here when `compat.ignoreWebsockets` is on,
which it always is for ComfyUI, so a long render you watch over its websocket
counts as idle and can be unloaded. Use a longer `ttl`, or `ttl: 0`; see
`guides/upstreams/comfyui`.

## `unloadTimeout` is a different thing

`ttl` decides *when* to unload. `unloadTimeout` decides *how long to wait* for
the process to exit once unloading starts.

```yaml
unloadTimeout: 10        # global default, seconds

models:
  docker-llama:
    unloadTimeout: 30    # docker stop is slow
```

It applies to TTL expiry and manual unloads. A model whose `unloadTimeout` is
`0` uses the global value. A swap waits up to `healthCheckTimeout` instead.

A model with a `cmdStop` counts as stopped only when both the process has
exited and `cmdStop` has returned, so a swap does not start the next model
while `docker stop` is still freeing the GPU. If `cmdStop` is still running at
the timeout, llama-swap logs a warning and moves on without killing it.

Raise it for anything slow to shut down: containers, vLLM, anything with a
`cmdStop` that talks to another daemon. Too low and llama-swap force-kills a
process mid-shutdown, which can leave a container running and its VRAM held.

For Docker, set `cmdStop: docker stop ${MODEL_ID}`. llama-swap otherwise stops
the local Docker client process, which can leave the container running. A
ten-minute idle timeout for a container therefore needs both settings:

```yaml
models:
  docker-llama:
    ttl: 600
    cmdStop: docker stop ${MODEL_ID}
    unloadTimeout: 30
```

On Windows the default stop is a forced `taskkill`, which leaves no time to
shut down. llama-server needs that time to write its `--cache-disk` prompt
cache, so have llama-swap send it Ctrl+Break instead:

```yaml
models:
  llama:
    cmd: C:/tools/llama-server.exe --cache-disk D:/cache --port ${PORT} -m model.gguf
    cmdStop: C:/tools/llama-swap.exe -send-ctrl-break ${PID}
    unloadTimeout: 180    # time to write a large cache
```

A process that is still running at the timeout is force-killed. Point `cmd` at
the server itself: a launcher such as a `.bat` file can exit before it.

## Unloading on demand

```console
$ curl http://localhost:8080/unload                        # everything
$ curl -X POST http://localhost:8080/api/models/unload      # everything
$ curl -X POST http://localhost:8080/api/models/unload/qwen-coder
```

The web UI's model list has an unload button per model that hits the same
endpoint.

## Pausing inference

An unload only lasts until the next request loads a model again. To keep the
GPU free, for example while playing a game, pause inference:

```console
$ curl -X POST http://localhost:8080/api/models/pause    # unload all, reject requests
$ curl -X POST http://localhost:8080/api/models/resume

# Pause or resume only one model
$ curl -X POST http://localhost:8080/api/models/pause/qwen-coder
$ curl -X POST http://localhost:8080/api/models/resume/qwen-coder
```

The model can be named by an alias; the lock is on the model it resolves to, so
it also applies through every other alias, selector or profile that leads there.
The Models page has per-model Lock / Unlock buttons and a global Lock / Unlock
button; a banner across the top shows while global inference is locked.

While paused, requests for an affected local model (`/v1/...`, `/upstream/...`,
`/comfyui/...`, `/audiocpp/...`) get a `503`, and startup preloading is skipped.
Requests that are running when you pause are stopped with their model. Peer
models are not affected. Pause state is saved in the configured store and kept
across restarts and config reloads. It stays with that store: after a change to
the store's path, the locks saved at the new path apply. An in-memory store
loses them on restart, or when a reload changes the store settings.

## Picking a value

- **Single GPU, one model at a time.** TTL buys you little — swapping already
  evicts the old model. `globalTTL: 0` is fine.
- **Several models resident together** (see `guides/routing/groups-and-matrix`). TTL is how
  you reclaim VRAM from the ones that have gone quiet. Something in the 300–900
  second range is a reasonable start.
- **Slow-loading models** (large weights, vLLM). A short TTL is expensive — you
  pay a long cold start on the next request. Give them a long TTL or `ttl: 0`
  and let the router evict them only when it must.
- **Keeping a small model always warm.** `ttl: 0` plus a `persistent` group.

## Related

- `reference/config/globalTTL` and `reference/config/unloadTimeout`
- `guides/routing/groups-and-matrix` — controlling what runs together
