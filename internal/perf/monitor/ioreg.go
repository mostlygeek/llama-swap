package monitor

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/shirou/gopsutil/v4/mem"
)

// Ioreg reads Apple Silicon GPU utilization and the unified memory in use by
// the GPU from `ioreg`. It does not need root, but has no temperature, power
// or fan data; add mactop for those.
type Ioreg struct{ schedule }

var _ perf.Collector = (*Ioreg)(nil)

func NewIoreg() *Ioreg { return &Ioreg{} }

func (i *Ioreg) Name() string { return config.MonitorIoreg }

func (i *Ioreg) Collect(ctx context.Context) ([]perf.Metric, error) {
	out, err := exec.CommandContext(ctx, "ioreg", "-r", "-c", "IOGPU", "-d", "1", "-f").Output()
	if err != nil {
		return nil, fmt.Errorf("ioreg: %w", err)
	}
	var memTotal uint64
	if vm, err := mem.VirtualMemoryWithContext(ctx); err == nil {
		memTotal = vm.Total
	}
	metrics := ParseIoregOutput(out, memTotal)
	if metrics == nil {
		return nil, errors.New("ioreg reported no GPU")
	}
	return metrics, nil
}

// ioreg output uses ` = ` (with spaces) for top-level device properties and
// `=` (no spaces) for values inside nested dictionaries such as
// PerformanceStatistics.
var (
	reIoregModel     = regexp.MustCompile(`"model"\s*=\s*"([^"]+)"`)
	reIoregCoreCount = regexp.MustCompile(`"gpu-core-count"\s*=\s*(\d+)`)
	reIoregUtil      = regexp.MustCompile(`"Device Utilization %"=(\d+)`)
	reIoregMemUsed   = regexp.MustCompile(`"In use system memory"=(\d+)`)
)

// ParseIoregOutput parses `ioreg -r -c IOGPU -d 1 -f` output. memTotal is
// the unified memory size in bytes, since Apple Silicon shares memory between
// CPU and GPU; 0 leaves the total out. It returns nil if no GPU is found.
func ParseIoregOutput(out []byte, memTotal uint64) []perf.Metric {
	utilMatch := reIoregUtil.FindSubmatch(out)
	memMatch := reIoregMemUsed.FindSubmatch(out)
	if utilMatch == nil && memMatch == nil {
		return nil
	}

	name := "Apple GPU"
	if m := reIoregModel.FindSubmatch(out); m != nil {
		name = string(m[1])
	}
	cores := 0
	if m := reIoregCoreCount.FindSubmatch(out); m != nil {
		cores, _ = strconv.Atoi(string(m[1]))
	}

	g := newGPUMetrics(perf.Device{ID: appleGPUID, Name: appleGPUName(name, cores)})
	if utilMatch != nil {
		util, err := strconv.ParseFloat(string(utilMatch[1]), 64)
		g.add(perf.MetricGPUUtil, util, err == nil, perf.UnitPercent)
	}
	if memMatch != nil {
		used, err := strconv.ParseFloat(string(memMatch[1]), 64)
		g.add(perf.MetricGPUMemUsed, used, err == nil, perf.UnitBytes)
	}
	g.add(perf.MetricGPUMemTotal, float64(memTotal), memTotal > 0, perf.UnitBytes)
	return g.out
}
