---
title: Video generation with /v1/videos
summary: Proxy the OpenAI style video API; a model is not swapped out while it has a video job, and async.wait leaves time to download the result.
category: guides
tags: [video, async, background, job, swapping, ttl, download, playground]
config_keys: [models.*.async, models.*.async.wait, models.*.ttl, models.*.concurrencyLimit, models.*.capabilities]
updated: 2026-12-22
---

# Video generation with /v1/videos

`POST /v1/videos` answers immediately with a job and the server makes the video
in the background. llama-swap follows each job and does not swap the model out,
or unload it for reaching its `ttl`, until the job has ended.

```yaml
models:
  wan-video:
    cmd: my-video-server --port ${PORT}
    ttl: 600
    async:
      wait: 60
    capabilities:
      in: [text]
      out: [video]
```

`capabilities` is optional. It lists the model first in the Playground's Videos
tab, which creates a video, shows its progress and downloads it when done.

| request | does |
| --- | --- |
| `POST /v1/videos` | creates a job; `model` in the JSON or form body picks the model |
| `GET /v1/videos/{id}` | status and progress |
| `GET /v1/videos/{id}/content` | downloads the finished video |
| `DELETE /v1/videos/{id}` | cancels or deletes the job |

Only the first request names a model. llama-swap remembers which model owns each
job and routes the others by ID.

## How long the model is held

llama-swap asks the server for the job's status every 2 seconds, so the client
does not need to stay connected. The model is released when:

- the job fails, or is cancelled
- the job completes and the video is downloaded
- the job completes and `async.wait` seconds pass without a download (never when
  it is `0`)
- the server stops or discards the video
- the job is unfinished and the server gives no usable status for 5 minutes

Many servers lose their finished videos when they stop. `async.wait` (default
60) is the time a client has to download one while another model is waiting to
load. Raise it for clients that check rarely. `0` has no time limit: the model is
held until the video is downloaded, the job is cancelled, or the server no longer
has the video. With no other model waiting, the video stays available until the
model is unloaded or the server discards it.

## How many jobs at once

A job uses one slot of the model's `concurrencyLimit` (default 10) until it
releases the model, also while it is queued on the server. Creating another job
with all slots taken answers 429. Requests about existing jobs need no slot.

## On the Activity page

A job is listed under In-flight Requests, with its progress, for as long as it
holds the model. The cancel button deletes a running job on the server. For a
finished job that is waiting to be downloaded it releases the model instead: if
another model is waiting, the swap starts at once and the video may be lost.

## What goes wrong

- **Requests for other models hang.** They are queued behind the job. Cancel it
  on the Activity page or with `DELETE /v1/videos/{id}`, or unload the model.
- **A model never unloads.** With `async.wait: 0`, a finished video nobody
  downloaded holds it, also past its `ttl`. Release it on the Activity page.
- **429 when creating a job.** Too many unfinished or undownloaded jobs, see
  above. Raise `concurrencyLimit`, or set a shorter `async.wait`.
- **`video ... not found`.** The model was stopped after the job was created, so
  the job is lost. Unloading by hand, pausing the model and reloading the config
  do not wait for jobs. Asking about a lost job does not load the model again.
- **A swap interrupts a job.** Only jobs created through `/v1/videos` are
  followed. Jobs created through `/upstream/<model>/v1/videos` are not.
- **`does not support peer models`.** The model must run on this llama-swap.
- **404 for `GET /v1/videos`.** Listing jobs is not supported. Tailcat clients
  without `admin` cannot use the video API at all.

## Related

- `guides/routing/capacity-and-queues`: how waiting requests are queued
- `guides/tools/fake-model`: try this without a GPU
