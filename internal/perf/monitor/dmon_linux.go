//go:build linux

package monitor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// linkRefresh is how often the negotiated PCIe link fields are re-read
// while the stream runs. The link can re-train under power management, so
// the startup values must not live forever.
const linkRefresh = 60 * time.Second

// linkQueryTimeout bounds one link query so a hung nvidia-smi call cannot
// stall the sample loop.
const linkQueryTimeout = 5 * time.Second

// setupErr returns err, or nil when ctx is already done: the Streamer
// contract says Stream returns nil when ctx is done, so a setup failure
// racing with cancellation is not reported as a stream failure.
func setupErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// PCIe link transfer rates in GT/s per lane, by generation.
var pcieGenRate = map[int]float64{
	1: 2.5,
	2: 5,
	3: 8,
	4: 16,
	5: 32,
	6: 64,
}

// Dmon streams per-GPU PCIe rx/tx throughput from `nvidia-smi dmon -s t`,
// plus the negotiated PCIe link ceiling of each GPU as gpu.pcie.limit.
//
// dmon prints two header lines starting with "#" and then one line per GPU
// per interval: "<idx> <rxpci MB/s> <txpci MB/s>". The MB/s dmon reports are
// decimal (10^6 bytes/s), verified against a measured H2D copy on a Gen3 x8
// link: dmon read ~6511 MB/s for a 6141 MB/s payload copy, the ~6% excess
// being TLP/protocol overhead counted on the wire.
//
// The ceiling is the raw line rate of the negotiated link, with no encoding
// or protocol efficiency factor: gen GT/s × width lanes ÷ 8 = MB/s per
// direction. Gen3 x8 is 8000 MB/s. dmon counts overhead, so a saturated
// link reads slightly above the ceiling; that is intended — 100% on the
// chart means "at or above line rate".
//
// The negotiated generation and width are sampled when the stream starts
// and re-read every linkRefresh: power management can drop an idle link
// to a lower generation, so the readout is a sample of the link, not a
// promise about it.
type Dmon struct {
	schedule
	path string
}

var _ perf.Streamer = (*Dmon)(nil)

func NewDmon(s config.DmonSettings) *Dmon {
	path := s.Path
	if path == "" {
		path = "nvidia-smi"
	}
	return &Dmon{path: path}
}

func (d *Dmon) Name() string { return config.MonitorDmon }

func (d *Dmon) Stream(ctx context.Context, every time.Duration, emit func([]perf.Metric)) error {
	bin, err := exec.LookPath(d.path)
	if err != nil {
		return setupErr(ctx, err)
	}

	// the startup query gets the same short deadline as a refresh: a hung
	// nvidia-smi must not keep the monitor from reporting or retrying
	qctx, cancel := context.WithTimeout(ctx, linkQueryTimeout)
	links, err := readDmonLinks(qctx, bin)
	cancel()
	if err != nil {
		return setupErr(ctx, err)
	}

	loop := max(1, int(every.Seconds()))
	cmd := exec.CommandContext(ctx, bin, "dmon", "-s", "t", "-d", strconv.Itoa(loop))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return setupErr(ctx, err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return setupErr(ctx, err)
	}

	// dmon prints one line per GPU per interval, like the nvidia-smi polling
	// loop. Each emit must carry every GPU's latest readings, because the
	// controller replaces a monitor's previous report with each one, so the
	// readings accumulate and every report is the combined snapshot — the
	// same nvidiaGPUs accumulator the nvidia-smi monitor uses.
	gpus := newNvidiaGPUs(time.Duration(loop) * time.Second)
	scanner := bufio.NewScanner(stdout)
	// lastGood is when a supported sample was last emitted, or when the
	// stream started. A driver that does not support the PCIe counters
	// prints "- -" for every GPU forever: the stream stays alive but never
	// emits, which would leave the controller waiting for a first reading
	// forever and block auto-pruning of every monitor. After two intervals
	// without a supported sample, emit an empty report so the controller
	// knows the monitor ran and has nothing to show; it is then pruned like
	// any monitor that adds nothing.
	lastGood := time.Now()
	// linkAt is when the negotiated link fields were last read. The link
	// can re-train while the stream runs (power management drops an idle
	// link to a lower generation), so refresh the fields periodically
	// instead of keeping the startup values forever.
	linkAt := lastGood
	// unknownAt is when an index missing from the link map was last looked
	// up, so a failed or still-omitted lookup is not retried on every line
	// while a hot-added GPU is still identified on the first line it appears.
	var unknownAt time.Time
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		now := time.Now()
		index, rx, tx, ok := ParseDmonLine(line)
		if !ok {
			if now.Sub(lastGood) > 2*time.Duration(loop)*time.Second {
				emit(nil)
				lastGood = now
			}
			continue
		}
		link, known := links[index]
		// Refresh the link fields when they are due, or when dmon reports a
		// GPU the map does not know (it appeared after startup). The query
		// gets its own short deadline so a hung nvidia-smi cannot stall the
		// sample loop, and both timers advance even on failure so neither a
		// broken driver nor a persistently missing index is re-queried on
		// every line. dmon and --query-gpu enumerate through the same NVML,
		// so a GPU dmon reports is one the driver sees; an index a re-read
		// still omits falls back to the dmon: device ID.
		if (!known && now.Sub(unknownAt) > linkRefresh) || (known && now.Sub(linkAt) > linkRefresh) {
			if known {
				linkAt = now
			} else {
				unknownAt = now
			}
			qctx, cancel := context.WithTimeout(ctx, linkQueryTimeout)
			ids, err := readDmonLinks(qctx, bin)
			cancel()
			if err == nil {
				links = ids
				link, known = links[index]
			}
		}
		lastGood = now
		emit(gpus.update(index, d.metrics(index, rx, tx, link, known, now), now))
	}

	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("nvidia-smi dmon exited: %v: %s", err, msg)
	}
	if err != nil {
		return fmt.Errorf("nvidia-smi dmon exited: %w", err)
	}
	return errors.New("nvidia-smi dmon exited")
}

// dmonLink is one GPU's negotiated PCIe link and its line-rate ceiling.
type dmonLink struct {
	uuid    string
	busID   string
	name    string
	gen     int
	width   int
	limitMB float64
}

// readDmonLinks maps every GPU's index to its UUID, bus ID, name and PCIe
// line-rate ceiling, so dmon's bare indices can produce device IDs that
// merge with the nvidia-smi monitor's.
func readDmonLinks(ctx context.Context, bin string) (map[int]dmonLink, error) {
	out, err := exec.CommandContext(ctx, bin,
		"--query-gpu=index,name,uuid,pci.bus_id,pcie.link.gen.current,pcie.link.width.current",
		"--format=csv,noheader,nounits",
	).Output()
	if err != nil {
		return nil, fmt.Errorf("nvidia-smi: reading PCIe links: %w", err)
	}
	return ParseDmonLinks(string(out))
}

// ParseDmonLinks parses `nvidia-smi --query-gpu=index,name,uuid,pci.bus_id,
// pcie.link.gen.current,pcie.link.width.current` CSV output, keyed by GPU
// index. A GPU whose link fields are not reported gets limitMB 0.
func ParseDmonLinks(out string) (map[int]dmonLink, error) {
	links := make(map[int]dmonLink)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 6 {
			return nil, fmt.Errorf("nvidia-smi: unexpected link line %q", line)
		}
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		index, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("nvidia-smi: bad GPU index %q", fields[0])
		}
		gen, genOK := perf.ParseFloat(fields[4])
		width, widthOK := perf.ParseFloat(fields[5])
		limit := 0.0
		if genOK && widthOK {
			limit = PcieLineRateMBPerSec(int(gen), int(width))
		}
		links[index] = dmonLink{
			uuid:    fields[2],
			busID:   fields[3],
			name:    fields[1],
			gen:     int(gen),
			width:   int(width),
			limitMB: limit,
		}
	}
	return links, nil
}

// PcieLineRateMBPerSec returns the raw PCIe line rate of a link in decimal
// MB/s per direction: gen GT/s × width lanes ÷ 8. No 128b/130b or protocol
// efficiency factor is applied. An unknown generation returns 0.
func PcieLineRateMBPerSec(gen, width int) float64 {
	rate, ok := pcieGenRate[gen]
	if !ok {
		return 0
	}
	return rate * float64(width) * 1e9 / 8 / 1e6
}

// ParseDmonLine parses one `nvidia-smi dmon -s t` data line
// ("<idx> <rxpci> <txpci>") into the GPU index and its rx/tx rates in MB/s.
// Header lines and lines with non-numeric fields are not data lines.
func ParseDmonLine(line string) (index int, rx, tx float64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return 0, 0, 0, false
	}
	index, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, 0, false
	}
	rx, rxOK := perf.ParseFloat(fields[1])
	tx, txOK := perf.ParseFloat(fields[2])
	if !rxOK || !txOK {
		return 0, 0, 0, false
	}
	return index, rx, tx, true
}

// metrics builds one GPU's PCIe metrics: rx and tx throughput, plus the
// link ceiling when the link is known.
func (d *Dmon) metrics(index int, rx, tx float64, link dmonLink, known bool, now time.Time) []perf.Metric {
	device := perf.Device{}
	if known {
		device = perf.Device{
			ID:    perf.GPUDeviceID(config.MonitorNvidiaSmi, link.busID, link.uuid, index),
			Index: index,
			Name:  link.name,
		}
	} else {
		device = perf.Device{
			ID:    fmt.Sprintf("%s:%d", config.MonitorDmon, index),
			Index: index,
		}
	}
	device.Kind = perf.DeviceGPU

	out := []perf.Metric{
		perf.NewMetricAt(perf.MetricGPUPcieRx, device, rx, perf.UnitMBPerSec, now),
		perf.NewMetricAt(perf.MetricGPUPcieTx, device, tx, perf.UnitMBPerSec, now),
	}
	if known && link.limitMB > 0 {
		out = append(out, perf.NewMetricAt(perf.MetricGPUPcieLimit, device, link.limitMB, perf.UnitMBPerSec, now))
	}
	// The negotiated link itself, so consumers can show "Gen3 x8" without
	// guessing the generation and width back from the line rate.
	if known && link.gen > 0 && link.width > 0 {
		out = append(out,
			perf.NewMetricAt(perf.MetricGPUPcieGen, device, float64(link.gen), perf.UnitNone, now),
			perf.NewMetricAt(perf.MetricGPUPcieWidth, device, float64(link.width), perf.UnitNone, now),
		)
	}
	return out
}
