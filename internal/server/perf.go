package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// perfSource is what the server reads performance metrics from. It is
// satisfied by *perf.Controller.
type perfSource interface {
	Enabled() bool
	Snapshot(ctx context.Context) ([]perf.Metric, error)
	History(ctx context.Context) ([]perf.Metric, error)
	Monitors() (monitors []perf.MonitorStatus, learning bool)
}

// perfAvailable reports whether performance metrics can be served.
func (s *Server) perfAvailable() bool {
	return s.perf != nil && s.perf.Enabled()
}

// handleMetrics serves Prometheus-format performance metrics. Returns 503 when
// performance monitoring is disabled.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !s.perfAvailable() {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("# performance monitor not available\n"))
		return
	}
	metrics, err := s.perf.Snapshot(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "# %s\n", err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writePrometheus(w, metrics)
}

// handleAPIPerformance serves the stored history for the Performance page as
// one series per device and metric. ?after=<unix ms> keeps only readings
// newer than that, for incremental updates.
func (s *Server) handleAPIPerformance(w http.ResponseWriter, r *http.Request) {
	if !s.perfAvailable() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]bool{"enabled": false})
		return
	}

	var after time.Time
	if raw := r.URL.Query().Get("after"); raw != "" {
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid 'after', use unix milliseconds")
			return
		}
		after = time.UnixMilli(ms)
	}

	history, err := s.perf.History(r.Context())
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusServiceUnavailable, err.Error())
		return
	}
	resp := perfSeriesResponse(history, after)
	resp.Now = time.Now().UnixMilli()
	resp.WaitingForModel = waitingForModel(s.perf)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// apiPerformance is the /api/performance payload.
type apiPerformance struct {
	Enabled bool          `json:"enabled"`
	Now     int64         `json:"now"` // server time, unix ms
	Devices []apiPerfDev  `json:"devices"`
	Series  []apiPerfLine `json:"series"`
	// WaitingForModel lists the monitors paused until a model is loaded
	// (the default unless disableIdlePause), so the page can say why GPU
	// stats are missing.
	WaitingForModel []string `json:"waitingForModel"`
}

// waitingForModel returns the monitors that require an active model and
// are stopped. Pruned monitors are stopped for another reason.
func waitingForModel(p perfSource) []string {
	monitors, _ := p.Monitors()
	waiting := []string{}
	for _, m := range monitors {
		if m.RequiresActiveModel && !m.Running && !m.Pruned {
			waiting = append(waiting, m.Name)
		}
	}
	return waiting
}

type apiPerfDev struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Index int    `json:"index"`
	Name  string `json:"name"`
}

// apiPerfLine is one metric of one device over time. T is unix ms and V the
// value at that time, in Unit. Source is the monitor of the latest reading.
type apiPerfLine struct {
	Device string    `json:"device"`
	Metric string    `json:"metric"`
	Unit   string    `json:"unit"`
	Source string    `json:"source"`
	T      []int64   `json:"t"`
	V      []float64 `json:"v"`
}

// perfSeriesResponse groups history into series, keeping readings newer than
// after. Devices are sorted by kind (system, cpu, net, gpu), index and ID,
// and series by device then metric name. A device's name and index come
// from its newest reading.
func perfSeriesResponse(history []perf.Metric, after time.Time) apiPerformance {
	type key struct{ device, metric string }
	devices := make(map[string]*apiPerfDev)
	devAt := make(map[string]time.Time) // newest reading per device
	lines := make(map[key]*apiPerfLine)
	for _, m := range history {
		if !m.Time().After(after) {
			continue
		}
		d := m.Device()
		dev := devices[d.ID]
		if dev == nil {
			dev = &apiPerfDev{ID: d.ID, Kind: string(d.Kind)}
			devices[d.ID] = dev
		}
		// history is in tick order, but metrics within a tick and from
		// different monitors are not in time order
		if !m.Time().Before(devAt[d.ID]) {
			dev.Index, dev.Name = d.Index, d.Name
			devAt[d.ID] = m.Time()
		}

		k := key{d.ID, m.Name()}
		line := lines[k]
		if line == nil {
			line = &apiPerfLine{Device: d.ID, Metric: m.Name()}
			lines[k] = line
		}
		line.Unit, line.Source = string(m.Unit()), m.Source()
		line.T = append(line.T, m.Time().UnixMilli())
		line.V = append(line.V, m.Value())
	}

	resp := apiPerformance{Enabled: true, Devices: []apiPerfDev{}, Series: []apiPerfLine{}}
	for _, d := range devices {
		resp.Devices = append(resp.Devices, *d)
	}
	sort.Slice(resp.Devices, func(i, j int) bool {
		a, b := resp.Devices[i], resp.Devices[j]
		if a.Kind != b.Kind {
			return perfKindOrder(a.Kind) < perfKindOrder(b.Kind)
		}
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		return a.ID < b.ID
	})
	order := make(map[string]int, len(resp.Devices))
	for i, d := range resp.Devices {
		order[d.ID] = i
	}
	for _, l := range lines {
		// history is oldest first per tick, but monitors read at different
		// times, so sort each series
		sortLine(l)
		resp.Series = append(resp.Series, *l)
	}
	sort.Slice(resp.Series, func(i, j int) bool {
		a, b := resp.Series[i], resp.Series[j]
		if a.Device != b.Device {
			return order[a.Device] < order[b.Device]
		}
		return a.Metric < b.Metric
	})
	return resp
}

func perfKindOrder(kind string) int {
	switch perf.DeviceKind(kind) {
	case perf.DeviceSystem:
		return 0
	case perf.DeviceCPU:
		return 1
	case perf.DeviceNet:
		return 2
	case perf.DeviceGPU:
		return 3
	}
	return 4
}

// sortLine sorts a series by time, keeping the order of equal times.
func sortLine(l *apiPerfLine) {
	if sort.SliceIsSorted(l.T, func(i, j int) bool { return l.T[i] < l.T[j] }) {
		return
	}
	idx := make([]int, len(l.T))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(i, j int) bool { return l.T[idx[i]] < l.T[idx[j]] })
	t, v := make([]int64, len(idx)), make([]float64, len(idx))
	for i, k := range idx {
		t[i], v[i] = l.T[k], l.V[k]
	}
	l.T, l.V = t, v
}

// promFamily is one Prometheus metric family built from a perf metric name.
type promFamily struct {
	name   string
	help   string
	typ    string
	labels func(perf.Device) string
	// scale converts the metric value to the family base unit before export;
	// 0 means the value is written unchanged
	scale float64
}

var cpuLabels = func(d perf.Device) string { return fmt.Sprintf(`core="%d"`, d.Index) }
var noLabels = func(perf.Device) string { return "" }
var gpuLabels = func(d perf.Device) string {
	return fmt.Sprintf(`gpu="%s",id="%d",name="%s"`, sanitizeLabel(d.ID), d.Index, sanitizeLabel(d.Name))
}

// promFamilies maps perf metric names to Prometheus families, in output order.
var promFamilies = []struct {
	metric string
	family promFamily
}{
	{perf.MetricCPUUtil, promFamily{"llamaswap_cpu_util_percent", "CPU utilization per core (0-100)", "gauge", cpuLabels, 0}},
	{perf.MetricMemTotal, promFamily{"llamaswap_memory_total_bytes", "Total memory in bytes", "gauge", noLabels, 0}},
	{perf.MetricMemUsed, promFamily{"llamaswap_memory_used_bytes", "Used memory in bytes", "gauge", noLabels, 0}},
	{perf.MetricMemFree, promFamily{"llamaswap_memory_free_bytes", "Free memory in bytes", "gauge", noLabels, 0}},
	{perf.MetricMemAvailable, promFamily{"llamaswap_memory_available_bytes", "Memory available without swapping, including reclaimable cache, in bytes", "gauge", noLabels, 0}},
	{perf.MetricSwapTotal, promFamily{"llamaswap_swap_total_bytes", "Total swap in bytes", "gauge", noLabels, 0}},
	{perf.MetricSwapUsed, promFamily{"llamaswap_swap_used_bytes", "Used swap in bytes", "gauge", noLabels, 0}},
	{perf.MetricGPUTemp, promFamily{"llamaswap_gpu_temperature_celsius", "GPU temperature in Celsius", "gauge", gpuLabels, 0}},
	{perf.MetricGPUMemTemp, promFamily{"llamaswap_gpu_vram_temperature_celsius", "GPU VRAM temperature in Celsius", "gauge", gpuLabels, 0}},
	{perf.MetricGPUUtil, promFamily{"llamaswap_gpu_util_percent", "GPU utilization percent (0-100)", "gauge", gpuLabels, 0}},
	{perf.MetricGPUMemUsed, promFamily{"llamaswap_gpu_memory_used_bytes", "GPU memory used in bytes", "gauge", gpuLabels, 0}},
	{perf.MetricGPUMemTotal, promFamily{"llamaswap_gpu_memory_total_bytes", "GPU memory total in bytes", "gauge", gpuLabels, 0}},
	{perf.MetricGPUFan, promFamily{"llamaswap_gpu_fan_speed_percent", "GPU fan speed percent (0-100)", "gauge", gpuLabels, 0}},
	{perf.MetricGPUPower, promFamily{"llamaswap_gpu_power_draw_watts", "GPU power draw in watts", "gauge", gpuLabels, 0}},
	{perf.MetricGPUPowerLimit, promFamily{"llamaswap_gpu_power_limit_watts", "GPU power limit in watts", "gauge", gpuLabels, 0}},
	{perf.MetricGPUPcieRx, promFamily{"llamaswap_gpu_pcie_rx_bytes_per_second", "GPU PCIe host-to-device traffic in bytes per second", "gauge", gpuLabels, 1e6}},
	{perf.MetricGPUPcieTx, promFamily{"llamaswap_gpu_pcie_tx_bytes_per_second", "GPU PCIe device-to-host traffic in bytes per second", "gauge", gpuLabels, 1e6}},
	{perf.MetricGPUPcieLimit, promFamily{"llamaswap_gpu_pcie_link_limit_bytes_per_second", "Negotiated PCIe link line rate per direction in bytes per second, no efficiency factor", "gauge", gpuLabels, 1e6}},
	{perf.MetricGPUPcieGen, promFamily{"llamaswap_gpu_pcie_link_generation", "PCIe generation of the negotiated link, e.g. 3", "gauge", gpuLabels, 0}},
	{perf.MetricGPUPcieWidth, promFamily{"llamaswap_gpu_pcie_link_width", "PCIe lane count of the negotiated link, e.g. 8", "gauge", gpuLabels, 0}},
}

// writePrometheus writes metrics in the Prometheus text format. Metrics that
// were not reported are left out rather than written as 0.
func writePrometheus(w io.Writer, metrics []perf.Metric) {
	byName := make(map[string][]perf.Metric)
	for _, m := range metrics {
		byName[m.Name()] = append(byName[m.Name()], m)
	}

	for _, f := range promFamilies {
		samples := byName[f.metric]
		if len(samples) == 0 {
			continue
		}
		writeFamilyHeader(w, f.family.name, f.family.help, f.family.typ)
		for _, m := range samples {
			value := m.Value()
			if f.family.scale != 0 {
				value *= f.family.scale
			}
			writeSample(w, f.family.name, f.family.labels(m.Device()), value)
		}
	}

	// GPU memory utilization is derived from used and total.
	type gpuMem struct {
		dev         perf.Device
		used, total float64
		hasUsed     bool
	}
	var memOrder []string
	mem := make(map[string]*gpuMem)
	for _, name := range []string{perf.MetricGPUMemTotal, perf.MetricGPUMemUsed} {
		for _, m := range byName[name] {
			id := m.Device().ID
			g := mem[id]
			if g == nil {
				g = &gpuMem{dev: m.Device()}
				mem[id] = g
				memOrder = append(memOrder, id)
			}
			if name == perf.MetricGPUMemTotal {
				g.total = m.Value()
			} else {
				g.used, g.hasUsed = m.Value(), true
			}
		}
	}
	wroteHeader := false
	for _, id := range memOrder {
		g := mem[id]
		if !g.hasUsed || g.total <= 0 {
			continue
		}
		if !wroteHeader {
			writeFamilyHeader(w, "llamaswap_gpu_memory_util_percent", "GPU memory used as a percent of total (0-100)", "gauge")
			wroteHeader = true
		}
		writeSample(w, "llamaswap_gpu_memory_util_percent", gpuLabels(g.dev), g.used/g.total*100)
	}

	var loads []string
	for _, interval := range []struct{ metric, label string }{
		{perf.MetricLoad1, "1m"}, {perf.MetricLoad5, "5m"}, {perf.MetricLoad15, "15m"},
	} {
		for _, m := range byName[interval.metric] {
			loads = append(loads, fmt.Sprintf(`interval="%s"`, interval.label), formatValue(m.Value()))
		}
	}
	if len(loads) > 0 {
		writeFamilyHeader(w, "llamaswap_load_average", "Load average", "gauge")
		for i := 0; i < len(loads); i += 2 {
			fmt.Fprintf(w, "llamaswap_load_average{%s} %s\n", loads[i], loads[i+1])
		}
	}

	// Interfaces in the order sysmon reported them, recv and sent together.
	type netIO struct {
		name       string
		recv, sent *float64
	}
	var ifaces []*netIO
	byIface := make(map[string]*netIO)
	for _, m := range metrics {
		if m.Name() != perf.MetricNetRecv && m.Name() != perf.MetricNetSent {
			continue
		}
		id := m.Device().ID
		n := byIface[id]
		if n == nil {
			n = &netIO{name: m.Device().Name}
			byIface[id] = n
			ifaces = append(ifaces, n)
		}
		v := m.Value()
		if m.Name() == perf.MetricNetRecv {
			n.recv = &v
		} else {
			n.sent = &v
		}
	}
	if len(ifaces) > 0 {
		writeFamilyHeader(w, "llamaswap_network_bytes_total", "Total network bytes transferred", "counter")
		for _, n := range ifaces {
			iface := sanitizeLabel(n.name)
			if n.recv != nil {
				writeSample(w, "llamaswap_network_bytes_total", fmt.Sprintf(`interface="%s",direction="recv"`, iface), *n.recv)
			}
			if n.sent != nil {
				writeSample(w, "llamaswap_network_bytes_total", fmt.Sprintf(`interface="%s",direction="sent"`, iface), *n.sent)
			}
		}
	}
}

func writeFamilyHeader(w io.Writer, name, help, typ string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func writeSample(w io.Writer, name, labels string, v float64) {
	value := formatValue(v)
	if labels == "" {
		fmt.Fprintf(w, "%s %s\n", name, value)
		return
	}
	fmt.Fprintf(w, "%s{%s} %s\n", name, labels, value)
}

// formatValue writes v without an exponent, so byte counts print as plain
// integers.
func formatValue(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// sanitizeLabel escapes characters that are invalid in Prometheus label values.
func sanitizeLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}
