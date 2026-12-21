---
title: Manage GGUF models
summary: Estimate GPU and host memory from a launch template, download, register and edit GGUF models, move them between disks, or delete unused files.
category: guides
tags: [model-manager, gguf, hugging-face, downloads, memory, storage]
config_keys: [modelManager.enabled, modelManager.apiKeys, modelManager.dirs, modelManager.templates, modelManager.freeMarginPercent, routing.router.use, routing.router.settings.groups, routing.router.settings.capacity.pools, routing.router.settings.capacity.placement, models.*.capacities, models.*.evict_cost, models.*.placement.maxReplicas, models.*.placement.maxContextTokens]
updated: 2026-12-19
---

# Manage GGUF models

## Enable access

Set the MANAGER_KEY environment variable to a private, random key. Create the
storage directories and grant the llama-swap process write access. Add this
block to a configuration that already defines a server-p40 macro and a
large-models group with a block list of members or `members: []`.

```yaml
modelManager:
  enabled: true
  apiKeys: ['${env.MANAGER_KEY}']
  dirs:
    - {id: cold, label: HDD, path: /models-cold/gguf/manager}
    - {id: fast, label: SSD, path: /models/gguf/manager}
  auditLog: /models-cold/gguf/manager-audit.jsonl
  freeMarginPercent: 0         # percent of each disk kept free; 0 = only the files must fit
  templates:
    p40:
      cmd: '${server-p40} --lazy-mode off'
      group: large-models
      defaultCtx: 8192
      maxCtx: 262144
      kvTypes: [q8_0, f16]
```

Open **Model Manager** over HTTPS or a local tunnel. The manager requires its
own key in addition to any global authentication. **Lock** clears the key
from this tab’s session. A 401 means credentials are missing or invalid.
For a 403, check the request origin, enabled setting and manager keys.

## Browse from Help

Sign in to **Model Manager**, then open **Help** in the same tab. Select a
tool-capable model and switch on **Model Manager**. Ask “Which Qwen4 GGUF
repositories are available?” or “Compare the quantizations in
unsloth/Qwen4-35B-A3B-GGUF.” The agent can search Hugging Face and list
file sizes, ten results at a time. Search terms go to Hugging Face through
the manager. The key stays out of the model prompt. Switch the option off
to use the documentation tools again.

The catalog is read-only. Downloading and registering are separate actions
in Model Manager. A file size alone cannot tell you whether a model fits.

## Input tensor placement

**GPU first** moves compatible input tables to a single dedicated GPU when
the estimated total fits after the VRAM reserve (5% by default).
**Balanced** keeps at least 15% free for automatic moves. **Manual** keeps
the template unchanged. The reserve does not reduce layers or context
already requested by the template.

Automatic placement needs a known dedicated device and usable attention
metadata. A single NVIDIA GPU defaults to CUDA0. Templates can explicitly
select a single device with `--device`, for example ROCm0, Vulkan0 or SYCL0.
On these other backends only standard F16/F32 input tables are considered.
Verify the device name against the installed llama-server build. Shared or
unknown memory, multiple accelerators, disabled GPU layers, speculative decoding and explicit
tensor overrides keep the template placement. On-demand tables stay on disk.

The registration preview reads local GGUF headers again. Check its command
and memory estimate before applying. In Settings, a GPU first preview shows
a possible launch command change. Saving Capacity changes scheduling only.
A full GPU reservation for an unrecognized model is a conservative fallback.
It does not mean the model uses the entire device or zero host memory.

## Estimate before downloading

Search **Hugging Face** by name or paste a repository or GGUF URL. Select a
disk and launch template. **Estimate** reads GGUF headers and follows the
template’s llama-server flags. For example, `-ngl` controls GPU layers,
`-ot` overrides tensor placement and `--load-mode` affects memory mapping.

Context covers the prompt, chat history, tool results and reply. A prompt
of 12,731 tokens exceeds an 8,192-token window. A 16,384-token window would
leave at most 3,653 tokens for the reply. In **Local → Register**, use
**Check on Hugging Face** to read the remote GGUF training context and
estimate memory. Pick a preset or enter a value within the template range.
Check again after changing the template, KV cache or projector. The remote
file can differ from a local copy. For files without a repository, check
the model card manually. Registration uses the selected value, even if the
model supports a much larger window. This does not resize a running model.

The q8_0 cache uses
about half the memory of f16. Include a vision projector for image input.
The card separates GPU and CPU weights, KV cache, projector and overhead.
Memory-mapped weights use the OS page cache. Expand **CPU tensors** to see
individual allocations. Hybrid models follow llama.cpp's cache rules:
recurrent layers (`full_attention_interval`) keep a small fixed state, and
sliding-window layers hold `n_swa × -np + -ub` tokens, rounded up to a
multiple of 256 and never more than the context, unless `--swa-full`.
Compute buffers are a fixed 1 GiB allowance, so long contexts with a large
`-ub` can need a few percent more than shown. Compare the estimate with current free memory too.
The fit indicator uses configured limits.

**Download** queues the selected files. Check **Tasks** for progress or
cancel and select the same download again to resume. A 507 means the disk
would fall below the configured free-space reserve. A 409 means the
repository changed since its files were listed: refresh it and select again.

## Register, move or delete

In **Local**, choose **Register**, review the template and settings, then
**Validate and preview**. **Apply registration** creates a configuration
backup and reloads llama-swap. Use a main file supplied with `-config`.
When detected GPU choices are available, you can pin this registration to one
card. If its capacity pool is known from an existing model, the manager selects
it; otherwise choose the pool explicitly. If a pool total does not match the
detected GPU size, choose whether the total is in MiB or GiB. Pool totals are
kept unchanged, with GiB reservations rounded upward.
If the configuration changed, refresh and preview again. A 504 means the
configuration was saved but the reload was not confirmed; the error names
the backup.

**Move to** copies all parts to the selected disk. For registered models,
the task waits for an idle server, backs up the configuration, updates the
path and reloads before removing the source. Track the destination in
**Tasks**. A conflicting target path returns 409. **Local** lists a split model once,
with its name, total size on disk and number of parts present. An incomplete
model shows how many parts are missing. Resume the download before managing it.

Every row has a **Delete** button. It permanently removes all parts after
confirmation. For a registered file it runs as a task: once no model is
loaded it removes the models that use the file from `models` and their
groups (backup kept), reloads, then deletes the file. Selector targets for
those model IDs are removed; other targets stay registered, and an empty
selector is removed. There is no undo.

## Edit a registered model

Open **Model Manager → Registered** and filter by model ID. You can also
choose **Edit** beside a registration in **Local**. Multiple IDs can use
the same file. Each edit affects one registration and keeps its ID and
model path. The file stays in place.

- **Details** sets the display name, description, visibility and aliases.
  Separate aliases with commas. Check clients before removing an alias.
- **Routing and limits** sets group membership, concurrent requests, the
  idle timeout in seconds and OMP_NUM_THREADS. Use -1 to inherit globalTTL
  or 0 to keep a loaded model resident.
- **Startup flags** exposes individual llama-server options when they can
  be identified safely. These include context, K and V cache types, GPU
  layers, reasoning and local vision projectors. Template switching requires
  a matching template in the main configuration. Changing a template leaves
  group membership unchanged unless you edit the group too.

Choose **Review changes** to validate the proposed configuration and compare
values. **Reset** discards the draft. The preview estimates memory for launch
changes when local GGUF headers are available and both cache types match.
Check manual capacity reservations in Settings after changing startup flags.
An estimate does not guarantee that the model will load.

**Save when idle** queues the edit. The task waits for all models to unload
and all requests to finish. You can cancel it in **Tasks** while waiting.
The manager rejects stale previews, backs up the configuration before writing,
and requests a reload. The task shows the backup path on success. If the
file changes, reopen the editor and review the current values.

The editor requires a block mapping in the main YAML file. For entries in
additional files, shared macros, arbitrary environment variables or custom
commands, edit the source configuration directly. Help retains read-only
catalog access.

## Settings

`vramGiB` and `ramGiB` default to 0: the estimate uses the largest GPU and
the host memory detected at start, including a container memory limit. Set
them only to override detection.

**Settings → Model Manager** edits `dirs`, `vramGiB`, `ramGiB`,
`freeMarginPercent` and template defaults with the manager key. Set template
commands and `allowedFlags` in the configuration file. A manager key cannot
add new commands or extend the list of permitted flags. The manager
offers only local disks as new dirs, refuses to drop a dir that still holds
registered models, and saves once no model is loaded, with a backup and a
reload. Keys, `enabled`, `auditLog` and `hfTokenFile` are edited in the file.
Dirs, template defaults and KV types that come from a `-config-dir` file
are read-only here: edit them in that file.

## Models, groups and router

Two cards under **Settings**, signed in with the same key, each with its own
**Save**:

- **Models and groups** sets each model's group and idle unload time
  (`ttl`; empty uses `globalTTL`, 0 never unloads) and adds or removes
  groups with their `swap`, `exclusive` and `persistent` flags. It refuses a
  model in two groups and removing a group a template registers into.
- **Router** switches between the `group` and `capacity` routers (see
  `guides/routing/groups-and-matrix`). With **Capacity** each local
  llama-server model gets the VRAM its estimate gives for its own command,
  context and KV type. Models it cannot estimate, such as sd.cpp, keep the
  VRAM they already have in the file and take the whole GPU, so they run
  alone, only when they have none. RAM becomes a pool when some model leaves
  weights or KV cache on the CPU, and stays one while the file has a RAM
  pool or a model with a RAM reservation.

Capacity can also use per-GPU memory budgets instead of shared resource pools.
Omit `gpus` to detect NVIDIA GPUs and their effective capacity (`memory.total`
minus `memory.reserved`) from the driver. Omit an individual `capacityMiB` to
auto-detect that GPU's capacity while keeping an explicit GPU selection. A
written `capacityMiB` remains an operator override. Runtime placement measures
memory used by other GPU processes and subtracts it from each fresh budget;
when the driver sample is missing or stale, new loads on that GPU are blocked.
Placement never falls back to CPU when driver detection or GPU admission fails.
In a config that defines the `server-p40` macro, a placement router can be
set up like this:

```yaml
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          # Omit gpus to detect all supported NVIDIA GPUs automatically.
          gpus:
            - {uuid: GPU-11111111-1111-1111-1111-111111111111, marginMiB: 1024}
            - {uuid: GPU-22222222-2222-2222-2222-222222222222, capacityMiB: 24576, marginMiB: 1024}
models:
  qwen:
    cmd: '${server-p40} -m /models/qwen.gguf'
    placement:
      singleMiB: 18000
      maxReplicas: 2
      maxContextTokens: 65536
```

`singleMiB` is the minimum whole-process reservation. After a successful load,
llama-swap records higher measured process VRAM for that effective launch
configuration and GPU. Changing the GGUF path, quantization, context, `-np`, KV
type, MTP/draft options, environment, or GPU starts from the configured
estimate again. Replacing a GGUF file in place does not change the path-based
signature, so learned demand remains until an effective launch option changes.
The measured value never lowers `singleMiB`; own process memory is subtracted
before external pressure is applied, so it is not counted twice.
`maxReplicas: 2` opts into at most one extra
single-GPU copy when a second GPU has enough budget; it does not duplicate a
split model. Leave it at 0 or 1 to disable replicas. Concurrent requests
otherwise share the same resident up to its configured concurrency limit and
wait in the bounded placement queue when it is full.

To serialize inference for a GPU-bound model in llama-swap, set
`models.<id>.concurrencyLimit: 1`. This limit applies to that logical model
across all clients; llama-swap does not identify which OpenClaw chat produced a
request. With `maxReplicas: 0` or `1`, one request runs at a time, and the
others wait up to `maxQueuedRequestsPerModel` (default 10); excess requests are
rejected with HTTP 429. With `maxReplicas: 2`, a single-GPU model can serve one
request per process when a second GPU is truly available. A split model remains
one process across its GPUs and is still limited to one active request when its
`concurrencyLimit` is 1.

`maxContextTokens` enables the `X-Llama-Swap-Context-Tokens` request header up
to that limit. The request needs a real credential and the separate
`allowHeaderFlag: context-tokens` grant; `allowHeaderFlag: gpu` does not permit
context changes. The header is removed before forwarding to the inference
server. A request without this header uses the model's configured context; if a
previous override left a different context resident, llama-swap waits for its
requests to finish, checks the configured-context plan against GPU budgets,
then stops and reloads the copy. An explicit context override follows the same
transition. If no feasible plan exists, it keeps the existing resident. For
strict `force` or `split` GPU targets set by a request or model policy, an idle
incompatible copy can be reloaded on the requested GPUs after the destination
plan is proven viable. Active requests finish first. `auto` and `prefer` do not
move a copy. When `maxReplicas: 2` and replica admission allows it, a
destination replica is loaded before any source copy is relocated. Policy
changes alone do not move resident models; the next request needing the new
strict target does. This
budget check cannot prove the model's real KV-cache use, so verify long-context
memory on the target hardware before enabling the override.

Saving the first time moves top-level `groups` under
`routing.router.settings`, comments included; they stay there, so switching
back to `group` keeps them.

```yaml
routing:
  router:
    use: capacity
    settings:
      groups: { ... }          # kept for switching back
      capacity:
        pools: {vram: 24576}
models:
  "qwen3-coder-30b-p40":
    cmd: ...
    ttl: 600
    capacities: {vram: 23445}
```

llama-swap does not measure memory. An estimate that is too low lets two
models load into memory that does not hold both, and the second fails to
start; host memory used while a model loads is not estimated at all. Watch a
model's real use before trusting capacity.

## Startup flags

**Settings → Startup flags** lists, read-only, the flags llama-swap started
with (`-config`, `-config-dir`, `-listen`, `-tls-cert-file`,
`-tls-key-file`, `-listen-tailcat`, `-watch-config`) and the matching
`LLAMA_SWAP_*` variables of the Docker image. They are not part of
`config.yaml`: change them in the systemd unit or container environment and
restart llama-swap.
