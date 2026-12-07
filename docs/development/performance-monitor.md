# Implementing a performance monitor

How to add a monitor to `internal/perf/monitor`. Written for agents: read it
before adding or changing a monitor.

## Architecture

- `internal/perf`: interfaces, `Controller`, device IDs, auto detect, pruning.
- `internal/perf/monitor`: one file per monitor, plus `New` (the factory).
- `internal/config/perf.go`: the monitor name and its settings type.
- `Controller` runs the monitors, merges readings per (device ID, metric
  name), stores a snapshot every `performance.every`, and keeps 1h of history.
- Consumers read `Snapshot` / `History` and transform the data themselves:
  - `/api/performance` and `/metrics` in `internal/server/perf.go`
  - the Performance page in `ui/src/routes/Performance.svelte`
  - `cmd/perftool` and `cmd/monitor-test`
- Merge rule:
  - Listed monitors: the **later** monitor wins per (device, metric).
  - Auto detected: the **earlier** one wins, and the later ones only add
    missing metrics. Monitors that add nothing are pruned
    (`internal/perf/prune.go`).
- llama-swap is CGO free. No cgo, and no packages that need it.

## Interfaces (`internal/perf/perf.go`)

- `Monitor` (all monitors):
  - `Name() string`: the `use` name, e.g. `config.MonitorNvidiaSmi`. It is
    also the default `Source` of metrics.
  - `Every() time.Duration` and `RequiresActiveModel() bool`: embed
    `schedule` (from `monitor.go`) to get these; `New` fills them in.
- Implement **one** of these, or both, in which case `Stream` is used:
  - `Collector`: `Collect(ctx) ([]Metric, error)`, called once per interval.
  - `Streamer`: `Stream(ctx, every, emit func([]Metric)) error`, which
    produces readings on its own.
- Optional:
  - `io.Closer`: closed when the Controller stops. Use it for sockets and
    handles held between readings.
  - `Backfiller`: `Backfill(from, to, every) [][]Metric` fills history at
    start. It is only for simulated data (`testdata-smi`), never for real
    monitors.
- `Metric`: build values with `perf.NewMetric(name, device, value, unit)`.
  - The Controller stamps `Source` and `Time`.
  - Use `perf.NewMetricAt` only when the reading time is not now.
- Add a compile-time check: `var _ perf.Collector = (*Foo)(nil)`.

## Collector vs Streamer

- **Collector**, the default. Use it when one reading is cheap: a CLI that
  prints and exits, a socket request, or a sysfs or `/proc` read.
  - Called right away, then every `Every()`. Calls never overlap.
  - Return an error when nothing could be read (tool missing, no GPUs). The
    Controller clears the monitor's readings and logs the first failure at
    warn, repeats of the same failure at debug, and recovery at info.
  - Use a timeout for subprocesses (see `runXpuSmi`), or a hung tool blocks
    every later reading.
  - Readings older than 3 intervals are dropped, so a hang ends up as
    "no data" rather than stale data.
  - Keep state between calls behind a mutex. Examples: deltas (sysmon CPU
    times, sysfs energy counters) and one-time discovery (xpu-smi PCI
    addresses, retried at most every 5 min).
- **Streamer**: use it when the tool has its own loop (`nvidia-smi --loop`,
  `mactop --interval`) and starting it each time is expensive.
  - Pass `every` to the tool's interval flag (rounded, minimum 1s).
  - Call `emit` with the **full** current set every time. A report
    replaces the previous one, so emit all devices seen so far, not just the
    line that changed (see `flattenByIndex` in nvidiasmi.go).
  - When `ctx` is done, return `nil`. Use `exec.CommandContext` so the child
    is killed.
  - Any other return is a failure. Return an error that carries the tool's
    stderr. The Controller restarts the stream after 5s, doubling the delay
    up to 30s, and resets the delay once a reading arrives.
  - Never return `nil` while ctx is alive. Use `errors.New("<tool> exited")`.

## Devices and IDs

- `perf.Device{Kind, ID, Index, Name}`. Kinds: `DeviceSystem` (ID
  `"system"`), `DeviceCPU`, `DeviceNet`, `DeviceGPU`.
- GPU IDs **must** come from `perf.GPUDeviceID(monitor, pci, uuid, index)`:
  - `pci:<dddd:bb:dd.f>`, if any PCI address is known. Pass the tool's raw
    string; `NormalizePCIAddress` handles nvidia-smi's 8-digit domain,
    missing domains and LACT IDs.
  - else `uuid:<uuid>`
  - else `<monitor>:<index>`, which never merges with another monitor.
- Get the PCI address if at all possible. That is how the same card seen by
  two monitors is merged. Ways to find it:
  - a column or flag in the tool (rocm-smi `--showbus`)
  - a one-time query (nvidia-smi bus IDs, `xpu-smi discovery -j`)
  - resolve `/sys/class/drm/cardN/device` (see `linkTargetBase`)
- If reading the address is expensive, read it once, not every poll. Look it
  up again only when an unknown GPU appears.
- `Index` is for display only. `Name` is the product name; fall back to
  something like `"Intel GPU 0"` when the tool reports N/A.
- Simulated devices use PCI domain `00ff` so they never merge with real ones.

## Metrics and units

- Use the names in `perf.go` (`MetricGPUUtil`, `MetricGPUMemUsed`, ...).
  Don't invent strings inline.
- Units:
  - bytes: convert MiB/KiB (`mib` const in monitor.go)
  - percent: 0–100
  - celsius
  - watts
- **Never report 0 for a missing value.** Leave the metric out.
  - `perf.ParseFloat` returns ok=false for `N/A`, `[Not Supported]`, empty
    strings and the like.
  - `newGPUMetrics(dev).add(name, v, ok, unit)` drops values that are not ok.
  - Also drop impossible values, e.g. a total of 0 or a negative reading.
- Report each (device, metric) at most once per reading. Tests use `byName`,
  which fails on duplicates.
- A new metric name needs every consumer updated:
  - the const in `perf.go`
  - a `promFamilies` entry in `internal/server/perf.go` (and its test)
  - the UI in `Performance.svelte`, if it should be shown
  - `formatValue` in `cmd/perftool`, if it has a new unit

## Conventions

- Parsing lives in exported pure functions (`ParseXpuSmiCSV`,
  `ParseNvidiaSmiLine`, `ParseRocmSmiCSV`) so it can be tested without the
  tool. `Collect`/`Stream` only run the tool and call the parser.
- Find CSV columns by header name, not position, wherever the tool prints
  headers (xpu-smi, rocm-smi). Tool versions reorder and rename columns.
- CLI monitors:
  - Compile on every OS and return an error from `Collect`/`Stream` when the
    CLI is missing (`exec.LookPath`). Parser tests run on every CI platform.
  - Take a `Path` setting; empty means look it up in PATH.
- OS-specific monitors use `foo_<goos>.go` with build tags, plus a
  `foo_other.go` stub whose constructor or `Collect` returns an error (see
  `d3dkmt_other.go`, `sysfs_other.go`).
- Avoid waking idle GPUs:
  - Prefer sources that don't (sysfs reads hwmon only while the GPU is in
    use).
  - Note in comments and docs when a tool wakes the card (rocm-smi does).
- `disableIdlePause`:
  - Monitors pause while no model is loaded unless it is set. GPU monitors
    follow the global value through `schedule`.
  - A monitor that never touches GPUs can implement `scheduler` to never
    pause by default (see `Sysmon.scheduleFor`).
- Comments say why, not what. Keep log messages to the Controller; monitors
  return errors.
- Run `gofmt`. Name tests `Test<Monitor>_<Case>`, e.g. `TestXpuSmi_ParseErrors`.

## Registering a monitor: checklist

1. `internal/config/perf.go`:
   - Add the const `Monitor<Name> = "<use name>"`.
   - Add a settings struct embedding `MonitorCommon` with `yaml:",inline"`.
   - Add it to `monitorSettings`.
   - Settings decode strictly, so unknown keys are config errors.
2. `internal/perf/monitor/monitor.go`: add a `case *config.<Name>Settings:`
   to `newMonitor`. `TestMonitor_NewForEveryName` fails until you do.
3. `internal/perf/monitor/<name>.go`: the monitor and its parser.
4. Auto detect (`internal/perf/auto.go`), only if it should run without
   config:
   - Add it to the OS's candidate list, in order of preference: the first
     monitor wins for each metric.
   - Make `monitorAvailable` cheap and side-effect free. The default checks
     for a CLI with the same name as the monitor.
   - Update the doc comment on `Auto` and `auto_test.go`.
5. `docs/config-schema.json`:
   - Add the name to the `use` enum.
   - Add an `allOf` if/then entry with its settings and
     `additionalProperties: false`.
   - Edit the text by hand to keep the formatting; don't round-trip it
     through a JSON encoder.
   - Run `go generate ./docs`.
6. Docs:
   - `docs/config.example.yaml`: the monitor list in the performance section.
   - `docs/kb/guides/operations/performance-monitoring.md`: the auto table,
     settings, and "What goes wrong". The KB check needs `config_keys` to
     resolve.
7. Tests:
   - `internal/config/perf_test.go`: settings decoding.
   - `config_schema_test.go`: valid and invalid entries.
   - Parser and fixture tests in the monitor package.

## Fixtures (`internal/perf/monitor/testdata`)

- Layout: `<monitor>/<machine>[.ext]`, or a directory when the monitor reads
  several files. Each fixture is fed to its own monitor only.
- Use **real captured output**. Record the exact command and tool version in
  `testdata/README.md`:
  - in the Monitors table, how it was captured
  - in the Machines table, a new machine: hardware, OS and kernel, date
- Reuse an existing machine name when capturing on the same box.
- Remove identifying data before committing:
  - Replace GPU UUIDs and GUIDs.
  - Never capture serial numbers.
  - Drop hostnames, process lists and network interfaces other than `lo`,
    ethernet and wifi.
  - Write down what was changed under Notes.
- Paths with colons (sysfs) go in a JSON file list, not a directory tree;
  Windows checkouts cannot create them.
- Monitors that read the filesystem take a root (`sysRoot`, `procRoot`, or
  gopsutil's `HOST_PROC` through the context) so tests can point them at a
  temp dir. See `collectSysmonFixture` and the sysfs tests.
- Helpers in `helpers_test.go`:
  - `readFixture(t, "<monitor>/<file>")`
  - `byDevice(metrics)`
  - `byName(t, metrics)`
- Assert exact maps of values per device. That catches unit mistakes,
  missing or extra metrics, and device ID changes.
- Also add small inline cases for edge cases: N/A fields, other tool
  versions, reordered columns, missing GPUs, errors.
- Test `Collect` end to end with a fake CLI: a shell script in `t.TempDir()`
  passed as `Path` (see `TestXpuSmi_Collect`).
- When a fixture has values you can't explain, note them in the README
  (e.g. rocm-smi waking the R9700).

## Trying it

- `go run ./cmd/perftool`: the auto detected monitors, merged, every 5s.
  Stats go to stdout, logs to stderr.
- `go run ./cmd/perftool -config cfg.yaml`: an explicit monitor list.
- `go run ./cmd/monitor-test -use <name>`: one reading per monitor.
- UI without GPUs: use `testdata-smi` (see
  `docs/kb/guides/operations/performance-monitoring.md`), then run llama-swap
  and `cd ui && LLAMA_SWAP_URL=http://localhost:<port> npx vite`.
- Before committing, check other OSes:
  - `GOOS=windows go vet ./internal/perf/...`
  - `GOOS=darwin go vet ./internal/perf/...`
- Then run `make test-dev`.
