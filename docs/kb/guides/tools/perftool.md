---
title: Debug GPU and system stats with perftool
summary: perftool runs llama-swap's performance monitors on their own and prints the merged stats, to see what a machine's GPU tools report or to test a performance config.
category: guides
tags: [perftool, performance, gpu, monitors, debugging, tools]
config_keys: [performance, performance.every, performance.monitors]
updated: 2026-11-28
---

# Debug GPU and system stats with perftool

`perftool` is a small program in the llama-swap repository. It runs the same
performance monitors, merging and config as llama-swap, without starting the
server or any models. Use it when the Performance page or `/metrics` shows
missing or wrong GPU values.

```sh
go build -o build/perftool ./cmd/perftool
```

## Usage

```sh
./build/perftool                      # auto detected monitors, every 5s
./build/perftool -every 10s           # another interval (minimum 5s)
./build/perftool -config config.yaml  # the config's performance section
./build/perftool -count 3             # print 3 snapshots and exit
```

It first prints the monitors it will run, then a snapshot of the merged
readings every interval until Ctrl-C, or until `-count` snapshots are
printed. Each value shows the monitor that
reported it:

```
monitors (auto detected, unneeded ones are pruned after a few readings):
  sysmon       every 5s
  sysfs        every 5s
  rocm-smi     every 5s
  lactd        every 5s

=== 00:00:49
  running: sysmon, sysfs; pruned: rocm-smi, lactd
  [pci:0000:05:00.0] AMD Radeon AI PRO R9700
    gpu.temp       22.0°C       sysfs
    gpu.power      1.0 W        sysfs
```

Stats go to stdout and debug logs go to stderr, so `./build/perftool 2>/dev/null`
shows only the stats.

## What goes wrong

- **`-config cannot be combined with -every`**: with `-config`, set
  `performance.every` in the file instead.
- **A monitor is listed but reports nothing**: its tool is missing or failing.
  The reason is in the stderr logs, e.g. `executable file not found`.
- **The same GPU shows twice**: two monitors gave it different IDs. GPUs
  normally show as `pci:<address>`; an ID like `uuid:...` or `xpu-smi:0`
  means that monitor could not find the PCI address.
- **An auto detected monitor shows as pruned**: every value it reported also
  came from a monitor earlier in the list, so llama-swap stops it too. Use
  `-config` with a `monitors` list to run it anyway.
- **Monitors that pause while idle** run anyway, since perftool has
  no models.

See [Performance monitoring](../operations/performance-monitoring.md) for the
monitors and their settings.
