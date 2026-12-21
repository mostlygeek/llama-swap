package monitor

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

const rocmSmiTimeout = 5 * time.Second

// RocmSmi reads AMD GPU stats by running rocm-smi once per interval.
type RocmSmi struct {
	schedule
	path string
}

var _ perf.Collector = (*RocmSmi)(nil)

func NewRocmSmi(s config.RocmSmiSettings) *RocmSmi {
	path := s.Path
	if path == "" {
		path = "rocm-smi"
	}
	return &RocmSmi{path: path}
}

func (r *RocmSmi) Name() string { return config.MonitorRocmSmi }

func (r *RocmSmi) Collect(ctx context.Context) ([]perf.Metric, error) {
	bin, err := exec.LookPath(r.path)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, rocmSmiTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, // #nosec G204 -- rocm-smi path is operator configuration, executed with fixed args
		"-i", "-P", "--showmaxpower", "-t", "-f", "-u", "--showmemuse",
		"--showmeminfo", "vram",
		"--showproductname", "--showbus", "--csv",
	).Output()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("rocm-smi timed out after %s", rocmSmiTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("rocm-smi: %w", err)
	}
	return ParseRocmSmiCSV(string(out)), nil
}

// ParseRocmSmiCSV parses `rocm-smi --csv` output. Some versions print one
// table per option, each starting with a "device,..." header, so the columns
// of every table are combined per card before building the metrics.
func ParseRocmSmiCSV(out string) []perf.Metric {
	cards := make(map[int]map[string]string)
	var header []string

	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if fields[0] == "device" {
			header = fields
			continue
		}
		if header == nil || len(fields) != len(header) {
			continue
		}
		index, err := strconv.Atoi(strings.TrimPrefix(fields[0], "card"))
		if err != nil {
			continue
		}
		cols := cards[index]
		if cols == nil {
			cols = make(map[string]string)
			cards[index] = cols
		}
		for i, name := range header {
			cols[strings.TrimSpace(name)] = strings.TrimSpace(fields[i])
		}
	}

	indexes := make([]int, 0, len(cards))
	for i := range cards {
		indexes = append(indexes, i)
	}
	sort.Ints(indexes)

	var metrics []perf.Metric
	for _, i := range indexes {
		metrics = append(metrics, rocmSmiCardMetrics(i, cards[i])...)
	}
	return metrics
}

func rocmSmiCardMetrics(index int, cols map[string]string) []perf.Metric {
	device := perf.Device{
		ID:    perf.GPUDeviceID(config.MonitorRocmSmi, cols["PCI Bus"], cols["GUID"], index),
		Index: index,
		Name:  rocmSmiName(cols),
	}
	g := newGPUMetrics(device)

	first := func(names ...string) (float64, bool) {
		for _, name := range names {
			if v, ok := perf.ParseFloat(cols[name]); ok {
				return v, true
			}
		}
		return 0, false
	}

	temp, ok := first("Temperature (Sensor edge) (C)", "Temperature (Sensor junction) (C)")
	g.add(perf.MetricGPUTemp, temp, ok, perf.UnitCelsius)
	memTemp, ok := first("Temperature (Sensor memory) (C)")
	g.add(perf.MetricGPUMemTemp, memTemp, ok, perf.UnitCelsius)
	fan, ok := first("Fan speed (%)")
	g.add(perf.MetricGPUFan, fan, ok, perf.UnitPercent)
	// Newer GPUs report current socket power; older ones and some newer ones
	// (where current is N/A) only report the average (#1154).
	power, ok := first("Current Socket Graphics Package Power (W)", "Average Graphics Package Power (W)")
	g.add(perf.MetricGPUPower, power, ok, perf.UnitWatts)
	limit, _ := first("Max Graphics Package Power (W)", "Maximum Graphics Package Power (W)")
	g.addPowerLimit(limit)
	util, ok := first("GPU use (%)")
	g.add(perf.MetricGPUUtil, util, ok, perf.UnitPercent)
	used, ok := first("VRAM Total Used Memory (B)")
	g.add(perf.MetricGPUMemUsed, used, ok, perf.UnitBytes)
	total, ok := first("VRAM Total Memory (B)")
	g.add(perf.MetricGPUMemTotal, total, ok && total > 0, perf.UnitBytes)

	return g.out
}

func rocmSmiName(cols map[string]string) string {
	device := "card" + strings.TrimPrefix(cols["device"], "card")
	gfx := cols["GFX Version"]
	suffix := " " + device
	if gfx != "" && gfx != "N/A" {
		suffix += " (" + gfx + ")"
	}
	for _, key := range []string{"Card Series", "Device Name"} {
		if v := cols[key]; v != "" && v != "N/A" {
			return v + suffix
		}
	}
	return device
}
