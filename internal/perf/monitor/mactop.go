package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// appleGPUID is the device ID of the Apple Silicon integrated GPU. mactop and
// ioreg both use it so their metrics merge.
const appleGPUID = "apple:0"

// Mactop streams Apple Silicon GPU utilization, temperature, power and fan
// speed from mactop's headless mode (https://github.com/metaspartan/mactop).
//
// mactop's memory figures are whole-system memory, so it reports no GPU
// memory. Use it together with ioreg, which reports the unified memory in use
// by the GPU.
type Mactop struct {
	schedule
	path string
}

var _ perf.Streamer = (*Mactop)(nil)

func NewMactop(s config.MactopSettings) *Mactop {
	path := s.Path
	if path == "" {
		path = "mactop"
	}
	return &Mactop{path: path}
}

func (m *Mactop) Name() string { return config.MonitorMactop }

func (m *Mactop) Stream(ctx context.Context, every time.Duration, emit func([]perf.Metric)) error {
	bin, err := exec.LookPath(m.path)
	if err != nil {
		return err
	}

	// mactop samples power over the interval, so give it at least a second.
	intervalMs := max(1000, int(every.Milliseconds()))
	cmd := exec.CommandContext(ctx, bin, "--headless", "--format", "json", "--interval", strconv.Itoa(intervalMs)) // #nosec G204 -- mactop path is operator configuration, executed with fixed args
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdout)
	// mactop's JSON objects can be large
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if metrics := ParseMactopLine(scanner.Text()); metrics != nil {
			emit(metrics)
		}
	}

	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("mactop exited: %v: %s", err, msg)
	}
	if err != nil {
		return fmt.Errorf("mactop exited: %w", err)
	}
	return errors.New("mactop exited")
}

// mactopOutput is the subset of mactop's headless JSON output that is used.
type mactopOutput struct {
	SocMetrics struct {
		GPUPower *float64 `json:"gpu_power"`
		GPUTemp  float64  `json:"gpu_temp"`
	} `json:"soc_metrics"`
	// pointers, so a missing value is left out rather than reported as 0
	GPUUsage   *float64 `json:"gpu_usage"`
	SystemInfo struct {
		Name         string `json:"name"`
		GPUCoreCount int    `json:"gpu_core_count"`
	} `json:"system_info"`
	Fans []struct {
		RPM    int `json:"rpm"`
		MinRPM int `json:"min_rpm"`
		MaxRPM int `json:"max_rpm"`
	} `json:"fans"`
	Temperatures []struct {
		Group string  `json:"group"`
		Avg   float64 `json:"avg_celsius"`
	} `json:"temperatures"`
}

// ParseMactopLine parses one line of mactop headless JSON output. It returns
// nil if the line cannot be parsed.
func ParseMactopLine(line string) []perf.Metric {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	var out mactopOutput
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		return nil
	}

	g := newGPUMetrics(perf.Device{ID: appleGPUID, Name: appleGPUName(out.SystemInfo.Name, out.SystemInfo.GPUCoreCount)})
	if out.GPUUsage != nil {
		g.add(perf.MetricGPUUtil, *out.GPUUsage, true, perf.UnitPercent)
	}
	if out.SocMetrics.GPUPower != nil {
		g.add(perf.MetricGPUPower, *out.SocMetrics.GPUPower, true, perf.UnitWatts)
	}
	g.add(perf.MetricGPUTemp, out.SocMetrics.GPUTemp, out.SocMetrics.GPUTemp > 0, perf.UnitCelsius)

	// Unified memory has no VRAM sensor; use the memory temperature group.
	for _, t := range out.Temperatures {
		if strings.EqualFold(t.Group, "Memory") && t.Avg > 0 {
			g.add(perf.MetricGPUMemTemp, t.Avg, true, perf.UnitCelsius)
			break
		}
	}

	// Average fan load across all fans as a percentage of their maximum
	// RPM, like the other monitors.
	var fanSum float64
	var fanCount int
	for _, f := range out.Fans {
		if f.MaxRPM > 0 {
			fanSum += min(100, max(0, float64(f.RPM)/float64(f.MaxRPM)*100))
			fanCount++
		}
	}
	if fanCount > 0 {
		g.add(perf.MetricGPUFan, fanSum/float64(fanCount), true, perf.UnitPercent)
	}
	return g.out
}

func appleGPUName(name string, cores int) string {
	if name == "" {
		name = "Apple GPU"
	}
	if cores > 0 {
		return fmt.Sprintf("%s (%d-core GPU)", name, cores)
	}
	return name
}
