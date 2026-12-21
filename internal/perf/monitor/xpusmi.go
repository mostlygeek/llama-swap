package monitor

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

const (
	xpuSmiTimeout = 5 * time.Second

	// xpuSmiRediscover is how long to wait before running discovery again
	// after it failed or found a GPU without a PCI address.
	xpuSmiRediscover = 5 * time.Minute
)

// xpuSmiFields is the --query-gpu list. ParseXpuSmiCSV reads columns by
// header name, so the order does not matter.
var xpuSmiFields = []string{
	"index",
	"name",
	"uuid",
	"temperature.gpu",
	"temperature.memory",
	"power.draw",
	"utilization.gpu",
	"memory.used",
	"memory.total",
	"fan.speed",
}

// XpuSmi reads Intel GPU stats by running xpu-smi once per interval. Some
// values, such as temperatures, need root.
//
// --query-gpu has no PCI address column, so the PCI address of each GPU
// comes from `xpu-smi discovery -j`, run on the first Collect. GPUs it has no
// address for fall back to their UUID, which does not merge with other
// monitors.
type XpuSmi struct {
	schedule
	path    string
	sysRoot string

	mu           sync.Mutex
	pci          xpuSmiPCI // nil until discovery succeeds
	complete     bool      // every GPU seen so far has a PCI address
	discoveredAt time.Time
}

var _ perf.Collector = (*XpuSmi)(nil)

func NewXpuSmi(s config.XpuSmiSettings) *XpuSmi {
	path := s.Path
	if path == "" {
		path = "xpu-smi"
	}
	return &XpuSmi{path: path, sysRoot: "/sys"}
}

func (x *XpuSmi) Name() string { return config.MonitorXpuSmi }

func (x *XpuSmi) Collect(ctx context.Context) ([]perf.Metric, error) {
	bin, err := exec.LookPath(x.path)
	if err != nil {
		return nil, err
	}

	out, err := runXpuSmi(ctx, bin, "--query-gpu="+strings.Join(xpuSmiFields, ","), "--format=csv,nounits")
	if err != nil {
		return nil, err
	}

	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.complete && time.Since(x.discoveredAt) >= xpuSmiRediscover {
		x.discoveredAt = time.Now()
		if dout, err := runXpuSmi(ctx, bin, "discovery", "-j"); err == nil {
			if pci, err := ParseXpuSmiDiscovery(dout, x.sysRoot); err == nil {
				x.pci = pci
			}
		}
	}

	metrics, err := ParseXpuSmiCSV(string(out), x.pci)
	if err != nil {
		return nil, err
	}
	x.complete = x.pci != nil
	for _, m := range metrics {
		if !strings.HasPrefix(m.Device().ID, "pci:") {
			x.complete = false // a new GPU, or discovery failed
			break
		}
	}
	return metrics, nil
}

func runXpuSmi(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, xpuSmiTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output() // #nosec G204 -- xpu-smi path is operator configuration, executed with fixed args
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("xpu-smi %s timed out after %s", args[0], xpuSmiTimeout)
	}
	if err != nil {
		return nil, fmt.Errorf("xpu-smi %s: %w", args[0], err)
	}
	return out, nil
}

// xpuSmiPCI maps xpu-smi device IDs and UUIDs to PCI addresses.
type xpuSmiPCI map[string]string

func (p xpuSmiPCI) lookup(index int, uuid string) string {
	if addr := p["index:"+strconv.Itoa(index)]; addr != "" {
		return addr
	}
	if uuid != "" {
		return p["uuid:"+strings.ToLower(uuid)]
	}
	return ""
}

// ParseXpuSmiDiscovery reads the PCI address of each GPU from
// `xpu-smi discovery -j`: pci_bdf_address, or else the PCI device behind
// drm_device (e.g. /dev/dri/card1) found through sysRoot/class/drm.
func ParseXpuSmiDiscovery(out []byte, sysRoot string) (xpuSmiPCI, error) {
	var d struct {
		Devices []struct {
			ID        *int   `json:"device_id"`
			UUID      string `json:"uuid"`
			PCI       string `json:"pci_bdf_address"`
			DRMDevice string `json:"drm_device"`
		} `json:"device_list"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return nil, fmt.Errorf("xpu-smi discovery: %w", err)
	}

	pci := make(xpuSmiPCI)
	for _, dev := range d.Devices {
		addr := perf.NormalizePCIAddress(dev.PCI)
		if addr == "" && dev.DRMDevice != "" && sysRoot != "" {
			card := filepath.Base(dev.DRMDevice)
			addr = perf.NormalizePCIAddress(linkTargetBase(filepath.Join(sysRoot, "class", "drm", card, "device")))
		}
		if addr == "" {
			continue
		}
		if dev.ID != nil {
			pci["index:"+strconv.Itoa(*dev.ID)] = addr
		}
		if uuid := strings.TrimSpace(dev.UUID); uuid != "" {
			pci["uuid:"+strings.ToLower(uuid)] = addr
		}
	}
	return pci, nil
}

// linkTargetBase returns the base name of the file path resolves to, or "".
func linkTargetBase(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return filepath.Base(resolved)
}

// ParseXpuSmiCSV parses `xpu-smi --query-gpu=... --format=csv,nounits`
// output. Columns are found by header name. Memory is in MiB. pci holds the
// PCI addresses from discovery and may be nil.
func ParseXpuSmiCSV(out string, pci xpuSmiPCI) ([]perf.Metric, error) {
	r := csv.NewReader(strings.NewReader(out))
	r.Comment = '#'
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1

	header, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, errors.New("xpu-smi returned no output")
	}
	if err != nil {
		return nil, fmt.Errorf("xpu-smi header: %w", err)
	}
	columns := make(map[string]int, len(header))
	for i, name := range header {
		columns[strings.ToLower(strings.TrimSpace(name))] = i
	}
	if _, ok := columns["index"]; !ok {
		return nil, errors.New("xpu-smi output has no index column")
	}

	var metrics []perf.Metric
	for {
		record, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("xpu-smi: %w", err)
		}
		value := func(column string) string {
			i, ok := columns[column]
			if !ok || i >= len(record) {
				return ""
			}
			return strings.TrimSpace(record[i])
		}

		index, err := strconv.Atoi(value("index"))
		if err != nil {
			continue
		}
		name := value("name")
		if perf.IsNotAvailable(name) {
			name = fmt.Sprintf("Intel GPU %d", index)
		}
		g := newGPUMetrics(perf.Device{
			ID:    perf.GPUDeviceID(config.MonitorXpuSmi, pci.lookup(index, value("uuid")), value("uuid"), index),
			Index: index,
			Name:  name,
		})
		field := func(column string) (float64, bool) {
			v, ok := perf.ParseFloat(value(column))
			return v, ok && v >= 0
		}

		temp, ok := field("temperature.gpu")
		g.add(perf.MetricGPUTemp, temp, ok, perf.UnitCelsius)
		memTemp, ok := field("temperature.memory")
		g.add(perf.MetricGPUMemTemp, memTemp, ok, perf.UnitCelsius)
		power, ok := field("power.draw")
		g.add(perf.MetricGPUPower, power, ok, perf.UnitWatts)
		util, ok := field("utilization.gpu")
		g.add(perf.MetricGPUUtil, util, ok, perf.UnitPercent)
		used, ok := field("memory.used")
		g.add(perf.MetricGPUMemUsed, used*mib, ok, perf.UnitBytes)
		total, ok := field("memory.total")
		g.add(perf.MetricGPUMemTotal, total*mib, ok && total > 0, perf.UnitBytes)
		fan, ok := field("fan.speed")
		g.add(perf.MetricGPUFan, fan, ok, perf.UnitPercent)

		metrics = append(metrics, g.out...)
	}
	if len(metrics) == 0 {
		return nil, errors.New("xpu-smi reported no GPUs")
	}
	return metrics, nil
}
