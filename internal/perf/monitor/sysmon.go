package monitor

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/load"
	"github.com/shirou/gopsutil/v4/mem"
	psnet "github.com/shirou/gopsutil/v4/net"
)

// Sysmon reads CPU, memory, swap, load average and network counters with
// gopsutil.
type Sysmon struct {
	schedule
	goos string

	// prevCPU is the previous per-CPU reading. CPU usage is the change
	// since then, so the first reading reports none. sysmon keeps it rather
	// than using gopsutil's cpu.Percent, which keeps one reading per
	// process, taken first from the host when the package loads.
	mu      sync.Mutex
	prevCPU []cpu.TimesStat
}

var _ perf.Collector = (*Sysmon)(nil)

func NewSysmon() *Sysmon { return &Sysmon{goos: runtime.GOOS} }

func (s *Sysmon) Name() string { return config.MonitorSysmon }

// scheduleFor ignores performance.disableIdlePause and never pauses by
// default: sysmon only reads kernel counters from /proc, which never wakes a
// GPU, so pausing it while no model is loaded saves nothing and loses the
// CPU and RAM stats. Its own disableIdlePause: false still pauses it.
func (s *Sysmon) scheduleFor(perfConf config.PerformanceConfig, cfg config.MonitorConfig) schedule {
	sched := schedule{every: perfConf.MonitorEvery(cfg)}
	if d := cfg.Settings.Common().DisableIdlePause; d != nil {
		sched.requireActive = !*d
	}
	return sched
}

var systemDevice = perf.Device{Kind: perf.DeviceSystem, ID: "system", Name: "system"}

func (s *Sysmon) Collect(ctx context.Context) ([]perf.Metric, error) {
	times, err := cpu.TimesWithContext(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("cpu: %w", err)
	}
	vm, err := mem.VirtualMemoryWithContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}

	s.mu.Lock()
	cpuPcts := cpuUsage(s.prevCPU, times, s.goos)
	s.prevCPU = times
	s.mu.Unlock()

	out := make([]perf.Metric, 0, len(cpuPcts)+16)
	for i, pct := range cpuPcts {
		n := cpuNumber(times[i], i)
		core := perf.Device{Kind: perf.DeviceCPU, ID: fmt.Sprintf("cpu:%d", n), Index: n, Name: fmt.Sprintf("core %d", n)}
		out = append(out, perf.NewMetric(perf.MetricCPUUtil, core, pct, perf.UnitPercent))
	}

	sys := func(name string, v float64, unit perf.Unit) {
		out = append(out, perf.NewMetric(name, systemDevice, v, unit))
	}
	sys(perf.MetricMemTotal, float64(vm.Total), perf.UnitBytes)
	sys(perf.MetricMemUsed, float64(vm.Used), perf.UnitBytes)
	// Windows reports only available memory, which counts the standby
	// cache; gopsutil copies it into Free.
	if s.goos != "windows" {
		sys(perf.MetricMemFree, float64(vm.Free), perf.UnitBytes)
	}
	sys(perf.MetricMemAvailable, float64(vm.Available), perf.UnitBytes)

	// Linux reports swap in /proc/meminfo, already read for memory.
	// Elsewhere gopsutil's VirtualMemory leaves it out.
	if s.goos == "linux" {
		sys(perf.MetricSwapTotal, float64(vm.SwapTotal), perf.UnitBytes)
		sys(perf.MetricSwapUsed, float64(vm.SwapTotal-vm.SwapFree), perf.UnitBytes)
	} else if swap, err := mem.SwapMemoryWithContext(ctx); err == nil {
		sys(perf.MetricSwapTotal, float64(swap.Total), perf.UnitBytes)
		sys(perf.MetricSwapUsed, float64(swap.Used), perf.UnitBytes)
	}

	// Disk space of the filesystem the process runs from. On Windows gopsutil
	// resolves "/" to the drive of the working directory.
	if du, err := disk.UsageWithContext(ctx, "/"); err == nil {
		sys(perf.MetricDiskTotal, float64(du.Total), perf.UnitBytes)
		sys(perf.MetricDiskFree, float64(du.Free), perf.UnitBytes)
	}

	// Windows has no load average; gopsutil only approximates it.
	if s.goos != "windows" {
		if avg, err := load.AvgWithContext(ctx); err == nil {
			sys(perf.MetricLoad1, avg.Load1, perf.UnitNone)
			sys(perf.MetricLoad5, avg.Load5, perf.UnitNone)
			sys(perf.MetricLoad15, avg.Load15, perf.UnitNone)
		}
	}

	// Network counters are not collected on macOS, where gopsutil reads them
	// by running netstat.
	if s.goos != "darwin" {
		if counters, err := psnet.IOCountersWithContext(ctx, true); err == nil {
			skip := map[string]bool{"lo": true}
			if s.goos == "windows" {
				if ifaces, err := psnet.InterfacesWithContext(ctx); err == nil {
					skip = windowsSkippedInterfaces(ifaces)
				}
			}
			for i, c := range counters {
				if skip[c.Name] {
					continue
				}
				iface := perf.Device{Kind: perf.DeviceNet, ID: "net:" + c.Name, Index: i, Name: c.Name}
				out = append(out,
					perf.NewMetric(perf.MetricNetRecv, iface, float64(c.BytesRecv), perf.UnitBytes),
					perf.NewMetric(perf.MetricNetSent, iface, float64(c.BytesSent), perf.UnitBytes),
				)
			}
		}
	}

	return out, nil
}

// windowsSkippedInterfaces returns the names of the interfaces not worth
// reporting on Windows: "Loopback Pseudo-Interface 1" and adapters that are
// not up, such as the Wi-Fi Direct ("Local Area Connection* 9") and
// Bluetooth adapters every laptop lists.
func windowsSkippedInterfaces(ifaces psnet.InterfaceStatList) map[string]bool {
	skip := make(map[string]bool)
	for _, iface := range ifaces {
		up, loopback := false, false
		for _, f := range iface.Flags {
			up = up || f == "up"
			loopback = loopback || f == "loopback"
		}
		if loopback || !up {
			skip[iface.Name] = true
		}
	}
	return skip
}

// cpuNumber returns the CPU's number from its name, e.g. 2 for "cpu2", or
// i, its position, when the name has no number. CPUs are identified by
// number, not position: with CPUs taken offline the online ones are not
// numbered 0..n-1.
func cpuNumber(t cpu.TimesStat, i int) int {
	if n, err := strconv.Atoi(strings.TrimPrefix(t.CPU, "cpu")); err == nil {
		return n
	}
	return i
}

// cpuUsage returns each CPU's busy percentage between two readings, the
// same way gopsutil's cpu.Percent does. It returns nil when there is no
// previous reading or the set of CPUs changed.
func cpuUsage(prev, cur []cpu.TimesStat, goos string) []float64 {
	if len(prev) == 0 || len(prev) != len(cur) {
		return nil
	}
	for i := range cur {
		if cpuNumber(prev[i], i) != cpuNumber(cur[i], i) {
			return nil
		}
	}
	busy := func(t cpu.TimesStat) (total, busy float64) {
		total = t.Total()
		if goos == "linux" {
			// guest time is counted in user time too
			total -= t.Guest + t.GuestNice
		}
		return total, total - t.Idle - t.Iowait
	}
	out := make([]float64, len(cur))
	for i := range cur {
		t1, b1 := busy(prev[i])
		t2, b2 := busy(cur[i])
		switch {
		case b2 <= b1:
			out[i] = 0
		case t2 <= t1:
			out[i] = 100
		default:
			out[i] = math.Min(100, math.Max(0, (b2-b1)/(t2-t1)*100))
		}
	}
	return out
}
