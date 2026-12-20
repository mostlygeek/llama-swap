package monitor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// nvidiaSmiFields is the --query-gpu list for the polling loop.
// ParseNvidiaSmiLine depends on the order. pci.bus_id is not in it: it never
// changes, and reading it costs nvidia-smi ~10ms of CPU per GPU per poll,
// several times more than all other fields together. readNvidiaBusIDs reads
// it once instead.
var nvidiaSmiFields = []string{
	"index",
	"name",
	"uuid",
	"temperature.gpu",
	"utilization.gpu",
	"memory.used",
	"memory.total",
	"fan.speed",
	"power.draw",
	"enforced.power.limit",
}

// Older captures omit the trailing power limit.
func validNvidiaFieldCount(n int) bool {
	return n == len(nvidiaSmiFields) || n == len(nvidiaSmiFields)-1
}

// NvidiaSmi streams NVIDIA GPU stats from `nvidia-smi --loop`.
type NvidiaSmi struct {
	schedule
	path string
}

var _ perf.Streamer = (*NvidiaSmi)(nil)

func NewNvidiaSmi(s config.NvidiaSmiSettings) *NvidiaSmi {
	path := s.Path
	if path == "" {
		path = "nvidia-smi"
	}
	return &NvidiaSmi{path: path}
}

func (n *NvidiaSmi) Name() string { return config.MonitorNvidiaSmi }

func (n *NvidiaSmi) Stream(ctx context.Context, every time.Duration, emit func([]perf.Metric)) error {
	bin, err := exec.LookPath(n.path)
	if err != nil {
		return err
	}

	busIDs, err := readNvidiaBusIDs(ctx, bin)
	if err != nil {
		return err
	}

	loop := max(1, int(every.Seconds()))
	cmd := exec.CommandContext(ctx, bin,
		"--query-gpu="+strings.Join(nvidiaSmiFields, ","),
		"--format=csv,noheader,nounits",
		"--loop", strconv.Itoa(loop),
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}

	// nvidia-smi prints one line per GPU per interval. Each line updates
	// that GPU, and every GPU read recently is emitted, because a report
	// replaces the monitor's previous one.
	gpus := newNvidiaGPUs(time.Duration(loop) * time.Second)
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if uuid, ok := nvidiaLineUUID(line); ok {
			if _, known := busIDs[uuid]; !known {
				// a GPU appeared after startup
				if ids, err := readNvidiaBusIDs(ctx, bin); err == nil {
					busIDs = ids
				}
			}
		}
		index, metrics, ok := ParseNvidiaSmiLine(line, busIDs)
		if !ok {
			continue
		}
		emit(gpus.update(index, metrics, time.Now()))
	}

	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("nvidia-smi exited: %v: %s", err, msg)
	}
	if err != nil {
		return fmt.Errorf("nvidia-smi exited: %w", err)
	}
	return errors.New("nvidia-smi exited")
}

// readNvidiaBusIDs returns the PCI bus ID of every GPU keyed by UUID. A GPU
// without one maps to "".
func readNvidiaBusIDs(ctx context.Context, bin string) (map[string]string, error) {
	out, err := exec.CommandContext(ctx, bin,
		"--query-gpu=uuid,pci.bus_id",
		"--format=csv,noheader,nounits",
	).Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: reading PCI bus IDs: %w", err)
	}
	return ParseNvidiaBusIDs(string(out)), nil
}

// ParseNvidiaBusIDs parses `nvidia-smi --query-gpu=uuid,pci.bus_id` CSV
// output into a map of UUID to bus ID.
func ParseNvidiaBusIDs(out string) map[string]string {
	ids := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		uuid, bus, ok := strings.Cut(line, ",")
		uuid = strings.TrimSpace(uuid)
		if !ok || uuid == "" {
			continue
		}
		bus = strings.TrimSpace(bus)
		if perf.IsNotAvailable(bus) {
			bus = ""
		}
		ids[uuid] = bus
	}
	return ids
}

// nvidiaLineUUID returns the uuid field of a polling line.
func nvidiaLineUUID(line string) (string, bool) {
	fields := strings.Split(line, ",")
	if !validNvidiaFieldCount(len(fields)) {
		return "", false
	}
	return strings.TrimSpace(fields[2]), true
}

// ParseNvidiaSmiLine parses one line of nvidia-smi CSV output in the order
// of nvidiaSmiFields, looking up each GPU's PCI bus ID by UUID in busIDs.
// Fields reported as N/A or [Not Supported] are left out.
func ParseNvidiaSmiLine(line string, busIDs map[string]string) (index int, metrics []perf.Metric, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return 0, nil, false
	}
	fields := strings.Split(line, ",")
	if !validNvidiaFieldCount(len(fields)) {
		return 0, nil, false
	}
	for i := range fields {
		fields[i] = strings.TrimSpace(fields[i])
	}

	index, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, nil, false
	}

	vendorUUID := fields[2]
	if perf.IsNotAvailable(vendorUUID) {
		vendorUUID = ""
	}
	device := perf.Device{
		ID:         perf.GPUDeviceID(config.MonitorNvidiaSmi, busIDs[fields[2]], fields[2], index),
		Index:      index,
		Name:       fields[1],
		VendorUUID: vendorUUID,
	}
	g := newGPUMetrics(device)

	temp, tempOK := perf.ParseFloat(fields[3])
	g.add(perf.MetricGPUTemp, temp, tempOK, perf.UnitCelsius)
	util, utilOK := perf.ParseFloat(fields[4])
	g.add(perf.MetricGPUUtil, util, utilOK, perf.UnitPercent)
	// GB10 and other unified memory GPUs report memory as N/A (#782).
	used, usedOK := perf.ParseFloat(fields[5])
	g.add(perf.MetricGPUMemUsed, used*mib, usedOK, perf.UnitBytes)
	total, totalOK := perf.ParseFloat(fields[6])
	g.add(perf.MetricGPUMemTotal, total*mib, totalOK && total > 0, perf.UnitBytes)
	fan, fanOK := perf.ParseFloat(fields[7])
	g.add(perf.MetricGPUFan, fan, fanOK, perf.UnitPercent)
	power, powerOK := perf.ParseFloat(fields[8])
	g.add(perf.MetricGPUPower, power, powerOK, perf.UnitWatts)
	if len(fields) == len(nvidiaSmiFields) {
		limit, _ := perf.ParseFloat(fields[9])
		g.addPowerLimit(limit)
	}

	return index, g.out, true
}

// nvidiaGPUs holds the latest readings of each GPU in an nvidia-smi stream.
type nvidiaGPUs struct {
	// maxAge is how long a GPU is kept without a new line: two loop
	// intervals plus slack, so a GPU that stops reporting, e.g. after
	// falling off the bus, is dropped instead of looking live forever.
	maxAge time.Duration
	gpus   map[int]nvidiaGPU
}

type nvidiaGPU struct {
	metrics []perf.Metric
	at      time.Time
}

func newNvidiaGPUs(loop time.Duration) *nvidiaGPUs {
	return &nvidiaGPUs{maxAge: 2*loop + time.Second, gpus: make(map[int]nvidiaGPU)}
}

// update stores the metrics of the GPU at index, read at now, and returns
// the metrics of every GPU read within maxAge, ordered by index.
func (g *nvidiaGPUs) update(index int, metrics []perf.Metric, now time.Time) []perf.Metric {
	g.gpus[index] = nvidiaGPU{metrics: metrics, at: now}
	indexes := make([]int, 0, len(g.gpus))
	n := 0
	for i, gpu := range g.gpus {
		if now.Sub(gpu.at) > g.maxAge {
			delete(g.gpus, i)
			continue
		}
		indexes = append(indexes, i)
		n += len(gpu.metrics)
	}
	sort.Ints(indexes)
	out := make([]perf.Metric, 0, n)
	for _, i := range indexes {
		out = append(out, g.gpus[i].metrics...)
	}
	return out
}
