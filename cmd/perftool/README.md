# perftool

Runs llama-swap's performance monitors on their own and prints the merged
stats. It uses the same monitors, merging and config as llama-swap, without
starting the server or any models. Use it to see what a machine's GPU tools
report, or to test a `performance` config before using it.

## Build

```sh
go build -o build/perftool ./cmd/perftool
```

Or run it straight from the repo with `go run ./cmd/perftool`.

## Usage

```
perftool [-every duration | -config file] [-count n]
```

- No flags: auto detects the monitors for this machine, as llama-swap does
  when `performance.monitors` is empty, and prints stats every 5s. After the
  first few readings, monitors that add nothing to the ones before them are
  pruned, as in llama-swap.
- `-every 10s`: prints stats at another interval (minimum 5s). It is also the
  polling interval for every monitor.
- `-config config.yaml`: runs the `performance` section of a llama-swap
  config: its monitors, settings and `every`. It cannot be combined with
  other flags; set those in the config instead. A config with
  `performance.disabled: true` is an error.
- `-count 3`: prints 3 snapshots and exits. It works with `-config` too.
  The default, 0, runs until Ctrl-C.

At startup it prints the monitors it will run, with each one's interval.
Then it prints a snapshot of the merged readings every interval until you
press Ctrl-C, or until `-count` snapshots are printed.

Stats go to stdout and logs go to stderr, at debug level, so monitor errors
such as a missing CLI or a failing tool show up there. To keep only the
stats:

```sh
./build/perftool 2>/dev/null
./build/perftool -config config.yaml 2>perftool.log
```

There are no models, so perftool runs as if a model were active:
monitors that pause while idle run too.

## Output

```
monitors (auto detected, unneeded ones are pruned after a few readings):
  sysmon       every 5s
  sysfs        every 5s
  rocm-smi     every 5s
  lactd        every 5s

=== 00:00:49
  running: sysmon, sysfs; pruned: rocm-smi, lactd
  [system] system
    mem.total      31063 MiB    sysmon
    mem.used       2929 MiB     sysmon
  [cpu:0] core 0
    cpu.util       1.0%         sysmon
  [pci:0000:05:00.0] AMD Radeon AI PRO R9700
    gpu.temp       22.0°C       sysfs
    gpu.fan        31.0%        sysfs
    gpu.power      1.0 W        sysfs
    gpu.mem.used   57 MiB       sysfs
```

In auto mode each snapshot starts with the monitors that run and the ones
that were pruned; the stderr log says why each was pruned. Each device is
shown with its ID. GPUs seen by several monitors share one
ID (normally `pci:<address>`) and show once. The last column is the monitor
that reported each value; when two report the same value, the first one
wins in auto mode and the one listed later wins with `-config`. A value that no monitor reports is left out. The first snapshot
can be partly empty while monitors take their first reading.
