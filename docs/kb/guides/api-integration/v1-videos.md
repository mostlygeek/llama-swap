---
title: Video generation with /v1/videos and sd-server
summary: Proxy the OpenAI style video API, sd-server's vid_gen API and Gufo's media jobs; a model is not swapped out while it has a job, and async.wait leaves time to download the result.
category: guides
tags: [video, async, background, job, swapping, ttl, download, playground, stable-diffusion.cpp, sd-server, sdcpp, vid_gen, gufo, music, sound-effects, 3d, upscale]
config_keys: [models.*.async, models.*.async.wait, models.*.ttl, models.*.concurrencyLimit, models.*.capabilities]
updated: 2026-12-30
---

# Video generation with /v1/videos and sd-server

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

## stable-diffusion.cpp

`sd-server` makes videos with its own API, which is followed in the same way:

| request | does |
| --- | --- |
| `POST /sdcpp/v1/vid_gen` | creates a job; `model` in the JSON body picks the model |
| `GET /sdcpp/v1/jobs/{id}` | status, and the video once completed |
| `POST /sdcpp/v1/jobs/{id}/cancel` | cancels the job |
| `GET /sdcpp/v1/capabilities?model=...` | samplers, formats, LoRAs and defaults; starts the model |

```yaml
models:
  minimax-h3:
    cmd: |
      sd-server --listen-port ${PORT}
      --diffusion-model /models/minimax_h3_fl2va-Q4_K_M.gguf
      --llm /models/qwen3vl_32b_minimax_h3-Q4_K_M.gguf
      --vae /models/minimax_h3_video_vae_fp16.safetensors
      --audio-vae /models/minimax_h3_audio_vae_fp32.safetensors
      --cors-origins https://llama-swap.example.com
    checkEndpoint: /sdcpp/v1/capabilities
```

- `sd-server` answers `403 Request origin is not allowed` when it is reached by a
  host name it does not know. List the address clients use for llama-swap in
  `--cors-origins`. Clients that use an IP address or `localhost` do not need it.
- The video is in the status of the completed job, as `result.b64_json`. The first
  request to read that status counts as the download and releases the model.
- `model` is removed before the request is forwarded, because `sd-server` uses it
  to select a recipe. Selecting one through llama-swap is not possible.
- `sd-server` discards a video 10 minutes after it was made, also with a longer
  `async.wait`.

In the Playground's Videos tab, choose `SD.cpp` next to the model. **Settings**
has the other options of the API, such as sampling, first and last frame, LoRAs
and a live preview. They are saved in the browser for each model, except for files
and LoRAs. Anything left empty uses the default from the `sd-server` command line, except for
the live preview: it is `proj`, a small and blurry image that costs next to nothing.
Choose `none` to turn it off, or `tae` or `vae` for a sharper and slower one.
Choose `webm` or `mp4` as the format to watch the video in the browser.

## Native images with sd-server

Choose SD.cpp in the Images tab and select an image model. Open Settings and
choose Load options to start the model and see its defaults, samplers, formats
and LoRAs. You can also provide an initial image, a mask and reference images.

Send `POST /sdcpp/v1/img_gen` with a JSON body such as
`{"model":"sd","prompt":"A lighthouse","preview":"proj"}`. Replace `sd` with
the configured model ID. The same status and cancel routes apply as for video.
A completed job returns the batch in `result.images[].b64_json`. Reading the
result releases the model.

## Music, sound effects and 3D with Gufo

Gufo's media routes that answer with a job are followed in the same way:
`/v1/audio/music`, `/v1/audio/sound-effects` and `/v1/3d/generations`. Each has
the requests of `/v1/videos` under its own path:

| request | does |
| --- | --- |
| `POST /v1/audio/music` | creates a job; `model` in the JSON or form body picks the model |
| `GET /v1/audio/music/{id}` | status and progress |
| `GET /v1/audio/music/{id}/content` | downloads the result |
| `GET /v1/audio/music/{id}/score` | the score of a music job |
| `DELETE /v1/audio/music/{id}` | cancels or deletes the job |

```yaml
models:
  yue2-3b:
    cmd: |
      gufo serve --host 127.0.0.1 --port ${PORT} audio-generation
      --model yue2-3b --served-model-name yue2-3b
    checkEndpoint: /ready
```

- Read the score before the content: downloading the content releases the
  model, and the job is lost if a swap follows.
- With `Prefer: wait` Gufo answers the `POST` with the result once the job has
  ended. That is one long request, and no job is followed: its status, score
  and `DELETE` answer 404 here. Reach them through `/upstream/<model>/...`,
  which needs the `upstream` grant. A client without it can leave `Prefer: wait`
  out, so that its job is followed.
- `POST /v1/images/upscale` answers with the image. It is routed by `model` like
  any other request.
- `/v1/videos/upscale` and `/v1/videos/interpolate` are not routed, because
  their job paths collide with those of `/v1/videos`. Reach them through
  `/upstream/<model>/...` with the `upstream` grant, where a swap can interrupt
  their jobs.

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
holds the model. The cancel button deletes a running job on the server, or with
`sd-server` asks it to stop, which can take until its current step is done. For a
finished job that is waiting to be downloaded it releases the model instead: if
another model is waiting, the swap starts at once and the video may be lost.

## What goes wrong

- **Requests for other models hang.** They are queued behind the job. Cancel it
  on the Activity page or with `DELETE /v1/videos/{id}`, or unload the model.
- **A model never unloads.** With `async.wait: 0`, a finished video nobody
  downloaded holds it, also past its `ttl`. Release it on the Activity page.
- **429 when creating a job.** Too many unfinished or undownloaded jobs, see
  above. Raise `concurrencyLimit`, or set a shorter `async.wait`.
- **`video ... not found` or `job ... not found`.** The model was stopped after the job was created, so
  the job is lost. Unloading by hand, pausing the model and reloading the config
  do not wait for jobs. Asking about a lost job does not load the model again.
- **A swap interrupts a job.** Only jobs created through `/v1/videos`,
  `/sdcpp/v1/vid_gen`, `/sdcpp/v1/img_gen` and Gufo's three routes above are
  followed. Jobs created through `/upstream/<model>/...` are not.
- **`does not support peer models`.** The model must run on this llama-swap.
- **404 for `GET /v1/videos`.** Listing jobs is not supported. Tailcat clients
  without `admin` cannot use any of these job APIs.

## Related

- `guides/routing/capacity-and-queues`: how waiting requests are queued
- `guides/tools/fake-model`: try this without a GPU
