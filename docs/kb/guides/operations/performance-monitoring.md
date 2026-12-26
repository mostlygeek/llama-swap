---
title: Performance monitoring and GPU stats
summary: Choose which monitors collect CPU, RAM and GPU stats, combine tools for mixed GPUs, and stop polling idle GPUs.
category: guides
tags: [performance, gpu, nvidia-smi, rocm-smi, lact, mactop, xpu-smi, sysfs, intel, metrics, prometheus, power, testdata-smi]
config_keys: [performance, performance.disabled, performance.every, performance.disableIdlePause, performance.monitors, performance.monitors.*.use, performance.monitors.*.settings]
updated: 2026-11-29
---

# Performance monitoring and GPU stats

llama-swap collects CPU, RAM and GPU stats for the Performance page and the
Prometheus `/metrics` endpoint. Each source is a **monitor**. With no
`monitors` list, llama-swap picks them for you, so most setups need no config.

When a GPU monitor reports a power limit, the Performance page shows power
draw alongside the limit sampled at that time, for example `4 / 300W`. If the
monitor only reports draw, the page shows watts without a limit.

## Auto detect

When `performance.monitors` is empty (the default), llama-swap runs `sysmon`
(CPU, RAM, swap, load, network) plus every GPU monitor it finds, in order of
preference:

| OS | Monitors, preferred first |
| --- | --- |
| Linux | sysmon, xpu-smi, sysfs, nvidia-smi, dmon, rocm-smi, lactd |
| Windows | sysmon, nvidia-smi, d3dkmt |
| macOS | sysmon, mactop, ioreg |

`sysfs` reads GPU stats straight from the Linux kernel (hwmon, amdgpu
counters, DRM fdinfo for Intel xe/i915), so AMD GPUs need no extra tools.
It cannot see NVIDIA GPUs on the proprietary driver; `nvidia-smi`, which
comes with that driver, covers them. GPU names come from libdrm's
`amdgpu.ids` (installed with Mesa) or `pci.ids` (hwdata).

On AMD APUs such as Strix Halo, sysfs reports GPU memory as the boot carveout
plus the system RAM the GPU may use (GTT): the memory models can actually
load into, not just a 512 MB carveout. The GTT limit is set by the kernel
options `amdgpu.gttsize` or `ttm.pages_limit`. `rocm-smi` and `lactd` report
the carveout only.

On Windows, `d3dkmt` reads every vendor's GPUs through the display driver,
and `nvidia-smi` (installed with the NVIDIA driver) takes over for NVIDIA
cards. For a discrete GPU d3dkmt reports its VRAM. For an integrated GPU,
such as the Radeon in a Ryzen laptop, it reports the carveout plus the
system RAM Windows lets the GPU share, like the APU case above: Task
Manager's dedicated plus shared GPU memory. It skips the Microsoft Basic
Render Driver and virtual display adapters, which report another GPU's
numbers as their own. d3dkmt reports no power: Windows gives it as a
percentage of a maximum it does not report.

Each value comes from the first monitor that reports it; later monitors only
add values the earlier ones do not report. After the first three readings,
llama-swap stops each monitor that adds nothing:

```
performance: auto detected monitors: sysmon, sysfs, rocm-smi, lactd
performance: pruned rocm-smi: everything it reports comes from sysfs
performance: pruned lactd: everything it reports comes from sysfs
performance: running monitors: sysmon, sysfs
```

llama-swap checks again when the GPUs being reported change, for example
when an external GPU is plugged in or a monitor starts failing, and every 10
minutes. Monitors you list yourself always run.

## Choosing monitors

List monitors to pick exactly what runs. Each entry has `use` and optional
`settings`:

```yaml
performance:
  every: 5s
  monitors:
    - use: sysmon
    - use: rocm-smi
      settings:
        path: /opt/rocm/bin/rocm-smi
    - use: nvidia-smi
      settings:
        every: 15s
```

Every monitor accepts `every` and `disableIdlePause`, which override the
global values. Extra settings: `path` for `nvidia-smi`, `dmon`, `rocm-smi`,
`xpu-smi` and `mactop`; `socket` for `lactd`. An unknown monitor or setting
stops the config from loading.

`dmon` adds per-GPU PCIe rx/tx throughput (`gpu.pcie.rx` / `gpu.pcie.tx`)
and the negotiated link ceiling (`gpu.pcie.limit`, plus `gpu.pcie.gen` and
`gpu.pcie.width`) to the Performance page. `path` points at the
`nvidia-smi` binary, because dmon is one of its subcommands:

```yaml
performance:
  monitors:
    - use: dmon
      settings:
        path: /usr/bin/nvidia-smi
```

The ceiling is the raw line rate of the negotiated link (generation GT/s
times lane count, divided by 8), with no encoding or protocol efficiency
factor, so a saturated link reads slightly above 100%: dmon counts
TLP/protocol overhead on the wire. The negotiated generation and width are
sampled when the monitor starts and refreshed every 60 seconds while it
runs. Power management can drop an idle link to a lower generation, so
a link change may take up to a minute to appear.

## Intel GPUs

- `xpu-smi` reports everything, but temperatures need root.
- `sysfs` needs no tools or root. It reads sensors only while a process holds
  the GPU, and counts VRAM only for processes of llama-swap's user, so it can
  read low when other users share the GPU.

Both identify GPUs by PCI address, so they can run together. Auto detect
prefers xpu-smi when it is installed, since it reports the whole device, and
keeps sysfs for the temperatures xpu-smi cannot read without root. In your
own list, put `sysfs` first and `xpu-smi` second so xpu-smi's values win.
xpu-smi gets the PCI address from `xpu-smi discovery -j`. If that fails, its
GPUs are identified by UUID and show separately from other monitors.

## Mixed GPUs and merging

All listed monitors run together. GPUs are matched by PCI address, so the same
card seen by two tools shows once, and an AMD and an NVIDIA card never merge
even if both tools call theirs GPU 0. When two monitors in your list report
the same value for the same GPU, **the one listed later wins**; values only
one of them reports are kept. Put your preferred source last. (Auto detect is
the opposite: its list is preferred first.)

On Apple Silicon, `mactop` gives temperature, power and fan but no GPU memory;
`ioreg` gives memory. Auto detect runs both.

## Idle GPUs and power

Polling a GPU can stop it from entering a low power state (around 7–15 W on
some laptops and ROCm hosts), so by default GPU monitors pause while no model
is starting, ready or stopping. When nothing is loaded, GPU values disappear
from `/metrics`, and the Performance page dims the last readings of those
GPUs instead of showing them as current.

Set `disableIdlePause: true` to keep polling GPUs while idle, for example to
watch temperatures, at the cost of their idle power. Set it globally or in a
single monitor's settings:

```yaml
performance:
  monitors:
    - use: sysmon
    - use: nvidia-smi
      settings:
        disableIdlePause: true
```

`sysmon` never pauses by default and ignores the global `disableIdlePause`:
it only reads kernel counters from `/proc`, which never wakes a GPU, so CPU,
RAM and network stats stay while idle. Set `disableIdlePause: false` in
sysmon's own settings to pause it too.

To turn off GPU stats but keep system stats, list only `sysmon`:

```yaml
performance:
  monitors:
    - use: sysmon
```

`disabled: true` turns off everything, hides the Performance page, and makes
`/metrics` return 503.

## Testing without a GPU

`testdata-smi` simulates GPUs running inference, for trying the Performance
page or a `/metrics` scraper on a machine without GPUs. It is never auto
detected. It fills the last hour of history at start, so the charts are full
right away.

```yaml
performance:
  monitors:
    - use: sysmon
    - use: testdata-smi
      settings:
        gpus: 4                # 1 to 16
        name: "NVIDIA GeForce RTX 3090"
        vramGiB: 24
        scenario: mixed        # idle, single, split or mixed
        omit: [gpu.power.limit] # test GPUs that only report power draw
```

`single` loads a model on GPU 0, `split` one model across all GPUs, and
`mixed` a different model on each GPU. Models load and unload every few
minutes and requests come in bursts. Its GPUs use PCI addresses in domain
`00ff`, so they never merge with real ones.

## What goes wrong

- **A GPU shows 0 or is missing a chart.** The tool did not report that value
  (for example `N/A` from nvidia-smi on GB10, or power from d3dkmt on
  Windows).
  Missing values are left out, not sent as 0. Add another monitor that reports
  it, such as `lactd`.
- **`every` below 5s** fails config validation, for the global value and for a
  monitor's own `every`.
- **A listed monitor's tool is missing.** It logs a warning and keeps retrying;
  other monitors keep working. Run `go run ./cmd/monitor-test -use <name>` to
  see what a monitor reads.
- **An auto detected monitor was pruned but you want its values.** A monitor
  earlier in the auto list reports the same values. To prefer the pruned one,
  list the monitors yourself with it last.
- **In a container**, vendor tools must be inside the image and the device
  passed through, or the monitor reports nothing.
- **A GPU is named like `AMD amdgpu 0x7551`.** sysfs found neither
  `/usr/share/libdrm/amdgpu.ids` nor `pci.ids`, common in minimal container
  images. Install `libdrm-common` (Debian/Ubuntu) or `libdrm` (Fedora, Arch).
