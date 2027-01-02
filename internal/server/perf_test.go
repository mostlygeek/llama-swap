package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakePerf is a perfSource with fixed metrics.
type fakePerf struct {
	since        time.Time
	historyReads int
	enabled      bool
	snapshot     []perf.Metric
	history      []perf.Metric
	monitors     []perf.MonitorStatus
}

func (f *fakePerf) Monitors() ([]perf.MonitorStatus, bool) { return f.monitors, false }

func (f *fakePerf) Enabled() bool { return f.enabled }
func (f *fakePerf) Snapshot(context.Context) ([]perf.Metric, error) {
	return f.snapshot, nil
}
func (f *fakePerf) History(_ context.Context, since time.Time) ([]perf.Metric, error) {
	f.since = since
	f.historyReads++
	return f.history, nil
}

// testMetric is a perf.Metric with every field set.
type testMetric struct {
	name   string
	device perf.Device
	value  float64
	time   time.Time
}

func (m testMetric) Name() string        { return m.name }
func (m testMetric) Device() perf.Device { return m.device }
func (m testMetric) Value() float64      { return m.value }
func (m testMetric) Unit() perf.Unit     { return perf.UnitNone }
func (m testMetric) Source() string      { return "test" }
func (m testMetric) Time() time.Time     { return m.time }

var (
	perfT0     = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sysDevice  = perf.Device{Kind: perf.DeviceSystem, ID: "system"}
	core0      = perf.Device{Kind: perf.DeviceCPU, ID: "cpu:0", Index: 0}
	core1      = perf.Device{Kind: perf.DeviceCPU, ID: "cpu:1", Index: 1}
	eth0       = perf.Device{Kind: perf.DeviceNet, ID: "net:eth0", Name: "eth0"}
	nvidiaGPU  = perf.Device{Kind: perf.DeviceGPU, ID: "pci:0000:01:00.0", Index: 0, Name: "RTX 4090"}
	amdGPU     = perf.Device{Kind: perf.DeviceGPU, ID: "pci:0000:03:00.0", Index: 0, Name: `R9700 "AI"`}
	uuidGPU    = perf.Device{Kind: perf.DeviceGPU, ID: "uuid:GPU-1", Index: 2, Name: "GPU"}
	secondTime = perfT0.Add(5 * time.Second)
)

const mib = 1024 * 1024

func tm(name string, d perf.Device, v float64, at time.Time) perf.Metric {
	return testMetric{name: name, device: d, value: v, time: at}
}

func TestServer_WritePrometheus(t *testing.T) {
	metrics := []perf.Metric{
		tm(perf.MetricCPUUtil, core0, 12.5, perfT0),
		tm(perf.MetricCPUUtil, core1, 50, perfT0),
		tm(perf.MetricMemTotal, sysDevice, 64*mib, perfT0),
		tm(perf.MetricLoad1, sysDevice, 1.5, perfT0),
		tm(perf.MetricLoad15, sysDevice, 0.5, perfT0),
		tm(perf.MetricNetRecv, eth0, 1234567890123, perfT0),
		tm(perf.MetricNetSent, eth0, 42, perfT0),
		tm(perf.MetricGPUTemp, nvidiaGPU, 65, perfT0),
		tm(perf.MetricGPUMemUsed, nvidiaGPU, 8*mib, perfT0),
		tm(perf.MetricGPUMemTotal, nvidiaGPU, 16*mib, perfT0),
		tm(perf.MetricGPUTemp, amdGPU, 40, perfT0),
	}
	var b strings.Builder
	writePrometheus(&b, metrics)
	out := b.String()

	for _, want := range []string{
		"# TYPE llamaswap_cpu_util_percent gauge\n",
		`llamaswap_cpu_util_percent{core="0"} 12.5` + "\n",
		`llamaswap_cpu_util_percent{core="1"} 50` + "\n",
		"llamaswap_memory_total_bytes 67108864\n",
		`llamaswap_load_average{interval="1m"} 1.5` + "\n",
		`llamaswap_load_average{interval="15m"} 0.5` + "\n",
		"# TYPE llamaswap_network_bytes_total counter\n",
		`llamaswap_network_bytes_total{interface="eth0",direction="recv"} 1234567890123` + "\n",
		`llamaswap_network_bytes_total{interface="eth0",direction="sent"} 42` + "\n",
		`llamaswap_gpu_temperature_celsius{gpu="pci:0000:01:00.0",id="0",name="RTX 4090"} 65` + "\n",
		`llamaswap_gpu_temperature_celsius{gpu="pci:0000:03:00.0",id="0",name="R9700 \"AI\""} 40` + "\n",
		`llamaswap_gpu_memory_util_percent{gpu="pci:0000:01:00.0",id="0",name="RTX 4090"} 50` + "\n",
	} {
		assert.Contains(t, out, want)
	}

	// metrics that were not reported are left out, not written as 0
	assert.NotContains(t, out, "llamaswap_gpu_power_draw_watts")
	assert.NotContains(t, out, "llamaswap_swap_total_bytes")
	assert.NotContains(t, out, `interval="5m"`)
	assert.Equal(t, 1, strings.Count(out, "# TYPE llamaswap_load_average"))
	assert.Equal(t, 1, strings.Count(out, "# TYPE llamaswap_gpu_temperature_celsius"))
}

func TestServer_SanitizeLabel(t *testing.T) {
	assert.Equal(t, `a\\b\"c\nd`, sanitizeLabel("a\\b\"c\nd"))
}

func TestServer_PerfSeriesResponse(t *testing.T) {
	history := []perf.Metric{
		tm(perf.MetricGPUTemp, nvidiaGPU, 64, perfT0.Add(time.Second)),
		tm(perf.MetricCPUUtil, core1, 20, perfT0),
		tm(perf.MetricCPUUtil, core0, 10, perfT0),
		tm(perf.MetricMemUsed, sysDevice, 2*mib, perfT0),
		tm(perf.MetricGPUTemp, amdGPU, 40, perfT0),
		tm(perf.MetricGPUTemp, uuidGPU, 30, perfT0),
		// a monitor that read before the previous one but was stored later
		tm(perf.MetricGPUTemp, nvidiaGPU, 60, perfT0),
		tm(perf.MetricMemUsed, sysDevice, 3*mib, secondTime),
		tm(perf.MetricGPUTemp, nvidiaGPU, 70, secondTime),
	}

	resp := perfSeriesResponse(history, time.Time{})
	var ids []string
	for _, d := range resp.Devices {
		ids = append(ids, d.ID)
	}
	assert.Equal(t, []string{"system", "cpu:0", "cpu:1", nvidiaGPU.ID, amdGPU.ID, uuidGPU.ID}, ids)

	require.Len(t, resp.Series, 6)
	assert.Equal(t, "system", resp.Series[0].Device)
	assert.Equal(t, []float64{2 * mib, 3 * mib}, resp.Series[0].V)
	assert.Equal(t, []int64{perfT0.UnixMilli(), secondTime.UnixMilli()}, resp.Series[0].T)

	nvidia := resp.Series[3]
	assert.Equal(t, nvidiaGPU.ID, nvidia.Device)
	assert.Equal(t, perf.MetricGPUTemp, nvidia.Metric)
	assert.Equal(t, "test", nvidia.Source)
	assert.Equal(t, []float64{60, 64, 70}, nvidia.V, "sorted by time")

	// after keeps only newer readings
	resp = perfSeriesResponse(history, perfT0.Add(time.Second))
	require.Len(t, resp.Series, 2)
	assert.Equal(t, []float64{3 * mib}, resp.Series[0].V)
	assert.Equal(t, []float64{70}, resp.Series[1].V)
}

func TestServer_PerfSeriesAfterMillis(t *testing.T) {
	history := []perf.Metric{
		tm(perf.MetricCPUUtil, core0, 10, perfT0.Add(time.Millisecond-time.Nanosecond)),
		tm(perf.MetricCPUUtil, core0, 20, perfT0.Add(time.Millisecond)),
	}
	page := perfSeriesResponse(history, time.Time{})
	require.Len(t, page.Series, 1)
	require.Len(t, page.Series[0].T, 2)

	// Poll with the timestamp the client actually received.
	after := time.UnixMilli(page.Series[0].T[0])
	next := perfSeriesResponse(history, after)
	require.Len(t, next.Series, 1)
	assert.Equal(t, []int64{after.UnixMilli() + 1}, next.Series[0].T)
	assert.Equal(t, []float64{20}, next.Series[0].V)
}

func TestServer_APIPerformance_Head(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	source := &fakePerf{enabled: true}
	s.perf = source

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/api/performance", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Zero(t, source.historyReads)
	assert.Empty(t, w.Body.String())

	source.enabled = false
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/api/performance", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Zero(t, source.historyReads)
}

func TestServer_APIPerformance(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	source := &fakePerf{enabled: true, history: []perf.Metric{
		tm(perf.MetricMemUsed, sysDevice, 2*mib, perfT0),
		tm(perf.MetricGPUTemp, nvidiaGPU, 65, secondTime),
	}}
	s.perf = source

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var body apiPerformance
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.True(t, body.Enabled)
	assert.NotZero(t, body.Now)
	assert.Len(t, body.Devices, 2)
	assert.Len(t, body.Series, 2)
	assert.Equal(t, []string{}, body.WaitingForModel)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance?after="+strconv.FormatInt(perfT0.UnixMilli(), 10), nil))
	assert.True(t, source.since.Equal(perfT0))
	body = apiPerformance{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Len(t, body.Series, 1)
	assert.Equal(t, nvidiaGPU.ID, body.Series[0].Device)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance?after=yesterday", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// Monitors paused while no model is loaded are listed, so the page can say
// GPU monitoring is off until a model loads.
func TestServer_APIPerformance_WaitingForModel(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.perf = &fakePerf{enabled: true, monitors: []perf.MonitorStatus{
		{Name: "sysmon", Running: true},
		{Name: "nvidia-smi", RequiresActiveModel: true},
		{Name: "rocm-smi", RequiresActiveModel: true, Pruned: true},
		{Name: "lactd", RequiresActiveModel: true, Running: true},
	}}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var body apiPerformance
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, []string{"nvidia-smi"}, body.WaitingForModel)
}

func TestServer_APIPerformance_Disabled(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.perf = &fakePerf{enabled: false}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestServer_HandleMetrics(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.perf = &fakePerf{enabled: true, snapshot: []perf.Metric{
		tm(perf.MetricGPUPower, nvidiaGPU, 300, perfT0),
		tm(perf.MetricGPUPowerLimit, nvidiaGPU, 350, perfT0),
	}}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "text/plain; version=0.0.4; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Contains(t, w.Body.String(), `llamaswap_gpu_power_draw_watts{gpu="pci:0000:01:00.0",id="0",name="RTX 4090"} 300`)
	assert.Contains(t, w.Body.String(), `llamaswap_gpu_power_limit_watts{gpu="pci:0000:01:00.0",id="0",name="RTX 4090"} 350`)
}
