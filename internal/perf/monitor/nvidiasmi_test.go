package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNvidiaSmi_ParseLine(t *testing.T) {
	line := "0, NVIDIA GeForce RTX 3080, GPU-12345678-1234-1234-1234-123456789abc, 65, 80, 8192, 10240, 75, 250.5, 320"
	busIDs := map[string]string{"GPU-12345678-1234-1234-1234-123456789abc": "00000000:0A:00.0"}

	index, metrics, ok := ParseNvidiaSmiLine(line, busIDs)
	require.True(t, ok)
	assert.Equal(t, 0, index)

	d := metrics[0].Device()
	assert.Equal(t, perf.DeviceGPU, d.Kind)
	assert.Equal(t, "pci:0000:0a:00.0", d.ID)
	assert.Equal(t, "GPU-12345678-1234-1234-1234-123456789abc", d.VendorUUID)
	assert.Equal(t, "NVIDIA GeForce RTX 3080", d.Name)

	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:       65,
		perf.MetricGPUUtil:       80,
		perf.MetricGPUMemUsed:    8192 * mib,
		perf.MetricGPUMemTotal:   10240 * mib,
		perf.MetricGPUFan:        75,
		perf.MetricGPUPower:      250.5,
		perf.MetricGPUPowerLimit: 320,
	}, byName(t, metrics))
}

func TestNvidiaSmi_ParseLineFractionalTemperature(t *testing.T) {
	line := "0, NVIDIA GeForce RTX 5060 Ti, GPU-1, 56.90, 93, 15297, 16311, 38, 78.28"
	_, metrics, ok := ParseNvidiaSmiLine(line, nil)
	require.True(t, ok)
	assert.Equal(t, 56.9, byName(t, metrics)[perf.MetricGPUTemp])
}

func TestNvidiaSmi_ParseLineNotAvailable(t *testing.T) {
	// GB10 reports memory as N/A and has no fan (#782).
	line := "1, NVIDIA GB10, GPU-abc, 45, 12, [N/A], [N/A], [N/A], 30.1, [N/A]"
	index, metrics, ok := ParseNvidiaSmiLine(line, map[string]string{"GPU-abc": "0000000F:01:00.0"})
	require.True(t, ok)
	assert.Equal(t, 1, index)
	assert.Equal(t, "pci:000f:01:00.0", metrics[0].Device().ID)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:  45,
		perf.MetricGPUUtil:  12,
		perf.MetricGPUPower: 30.1,
	}, byName(t, metrics))
}

func TestNvidiaSmi_ParseLineFallsBackToUUID(t *testing.T) {
	line := "0, NVIDIA GPU, GPU-abc, 45, 12, 1, 2, 3, 4"
	for _, busIDs := range []map[string]string{nil, {"GPU-abc": ""}, {"GPU-other": "00000000:01:00.0"}} {
		_, metrics, ok := ParseNvidiaSmiLine(line, busIDs)
		require.True(t, ok)
		assert.Equal(t, "uuid:GPU-abc", metrics[0].Device().ID)
		assert.Equal(t, "GPU-abc", metrics[0].Device().VendorUUID)
	}
}

func TestNvidiaSmi_ParseBusIDs(t *testing.T) {
	out := "GPU-eb16, 00000000:05:00.0\nGPU-ea47, 00000000:06:00.0\nGPU-gb10, [N/A]\n\n"
	assert.Equal(t, map[string]string{
		"GPU-eb16": "00000000:05:00.0",
		"GPU-ea47": "00000000:06:00.0",
		"GPU-gb10": "",
	}, ParseNvidiaBusIDs(out))
}

func TestNvidiaSmi_ParseLineInvalid(t *testing.T) {
	for _, line := range []string{
		"",
		"0, NVIDIA GPU, GPU-123",
		"x, NVIDIA GPU, GPU-abc, 45, 12, 1, 2, 3, 4",
		"0, NVIDIA GPU, GPU-abc, 45, 12, 1, 2, 3, 4, 5, 6",
	} {
		_, _, ok := ParseNvidiaSmiLine(line, nil)
		assert.False(t, ok, line)
	}
}

func TestNvidiaSmi_P40RTX3090(t *testing.T) {
	// driver 580.178.04, idle; P40s have no fan
	busIDs := ParseNvidiaBusIDs(readFixture(t, "nvidia-smi/p40-3090/bus-ids.csv"))
	require.Len(t, busIDs, 4)

	// the loop prints every GPU once per interval; keep the last reading
	gpus := make(map[int][]perf.Metric)
	for _, line := range strings.Split(readFixture(t, "nvidia-smi/p40-3090/loop.csv"), "\n") {
		if line == "" {
			continue
		}
		index, metrics, ok := ParseNvidiaSmiLine(line, busIDs)
		require.True(t, ok, line)
		gpus[index] = metrics
	}
	require.Len(t, gpus, 4)

	want := []struct {
		id, name, uuid string
		hasFan         bool
	}{
		{"pci:0000:05:00.0", "Tesla P40", "GPU-00000000-0000-0000-0000-000000000000", false},
		{"pci:0000:06:00.0", "Tesla P40", "GPU-00000000-0000-0000-0000-000000000001", false},
		{"pci:0000:09:00.0", "NVIDIA GeForce RTX 3090", "GPU-00000000-0000-0000-0000-000000000002", true},
		{"pci:0000:0a:00.0", "NVIDIA GeForce RTX 3090", "GPU-00000000-0000-0000-0000-000000000003", true},
	}
	for i, w := range want {
		d := gpus[i][0].Device()
		assert.Equal(t, w.id, d.ID)
		assert.Equal(t, w.name, d.Name)
		assert.Equal(t, w.uuid, d.VendorUUID)
		m := byName(t, gpus[i])
		assert.Equal(t, float64(24576*mib), m[perf.MetricGPUMemTotal], w.id)
		assert.Contains(t, m, perf.MetricGPUTemp, w.id)
		assert.Contains(t, m, perf.MetricGPUPower, w.id)
		_, fan := m[perf.MetricGPUFan]
		assert.Equal(t, w.hasFan, fan, w.id)
	}
	assert.Equal(t, 41.0, byName(t, gpus[2])[perf.MetricGPUFan])
}

func TestNvidiaSmi_P40UUIDUtilization(t *testing.T) {
	busIDs := ParseNvidiaBusIDs(readFixture(t, "nvidia-smi/p40-3090/bus-ids.csv"))
	require.Len(t, busIDs, 4)

	devices := make(map[int]perf.Device)
	for _, line := range strings.Split(readFixture(t, "nvidia-smi/p40-3090/loop.csv"), "\n") {
		if line == "" {
			continue
		}
		index, metrics, ok := ParseNvidiaSmiLine(line, busIDs)
		require.True(t, ok, line)
		devices[index] = metrics[0].Device()
	}
	require.Len(t, devices, 4)

	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var metrics []perf.Metric
	want := make(map[string]perf.GPUUtilization)
	for index, device := range devices {
		// The index is display-only, so reverse it: identity must come from
		// the UUID, not from the hardware index.
		device.Index = len(devices) - 1 - index
		percent := float64(25 * (index + 1))
		sampledAt := at.Add(time.Duration(index) * time.Second)
		metrics = append(metrics, perf.NewMetricAt(perf.MetricGPUUtil, device, percent, perf.UnitPercent, sampledAt))
		// the fixture UUIDs are already canonical: uppercase GPU prefix,
		// lowercase hexadecimal
		want[device.VendorUUID] = perf.GPUUtilization{Percent: percent, SampledAt: sampledAt}
	}

	assert.Equal(t, want, perf.GPUUtilizationByUUID(metrics))
}

func TestNvidiaSmi_DropsGPUsThatStopReporting(t *testing.T) {
	metric := func(i int) []perf.Metric {
		return []perf.Metric{perf.NewMetric(perf.MetricGPUUtil, perf.Device{Index: i}, 1, perf.UnitPercent)}
	}
	indexes := func(ms []perf.Metric) []int {
		var out []int
		for _, m := range ms {
			out = append(out, m.Device().Index)
		}
		return out
	}

	g := newNvidiaGPUs(time.Second) // keeps a GPU for 3s
	start := time.Now()
	g.update(1, metric(1), start)
	assert.Equal(t, []int{0, 1}, indexes(g.update(0, metric(0), start)))

	// GPU 1 stops reporting while GPU 0 keeps going
	assert.Equal(t, []int{0, 1}, indexes(g.update(0, metric(0), start.Add(3*time.Second))))
	assert.Equal(t, []int{0}, indexes(g.update(0, metric(0), start.Add(4*time.Second))))
}
