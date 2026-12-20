package perf

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var gpuSampleTime = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

const (
	gpuUUID0 = "GPU-00000000-0000-0000-0000-000000000000"
	gpuUUID1 = "GPU-11111111-1111-1111-1111-111111111111"
)

func utilAt(dev Device, percent float64, at time.Time) Metric {
	return NewMetricAt(MetricGPUUtil, dev, percent, UnitPercent, at)
}

func gpuDevice(uuid string, index int) Device {
	return Device{Kind: DeviceGPU, ID: "pci:0000:05:00.0", Index: index, Name: "Tesla P40", VendorUUID: uuid}
}

func TestPerf_GPUUtilizationByUUID_LatestSample(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	newer := gpuSampleTime.Add(10 * time.Second)

	got := GPUUtilizationByUUID([]Metric{
		utilAt(dev, 80, newer),
		utilAt(dev, 10, gpuSampleTime),
	})
	require.Equal(t, map[string]GPUUtilization{
		gpuUUID0: {Percent: 80, SampledAt: newer},
	}, got)
}

func TestPerf_GPUUtilizationByUUID_StaleSampleKeepsNewer(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	newer := gpuSampleTime.Add(time.Minute)

	// the stale reading arrives last, from a slow monitor
	got := GPUUtilizationByUUID([]Metric{
		utilAt(dev, 10, gpuSampleTime),
		utilAt(dev, 90, newer),
		utilAt(dev, 5, gpuSampleTime.Add(-time.Minute)),
	})
	assert.Equal(t, GPUUtilization{Percent: 90, SampledAt: newer}, got[gpuUUID0])
}

func TestPerf_GPUUtilizationByUUID_TieKeepsHigher(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	for _, order := range [][]float64{{10, 90}, {90, 10}, {50, 50}} {
		var metrics []Metric
		for _, v := range order {
			metrics = append(metrics, utilAt(dev, v, gpuSampleTime))
		}
		got := GPUUtilizationByUUID(metrics)
		assert.Equal(t, math.Max(order[0], order[1]), got[gpuUUID0].Percent, "order %v", order)
		assert.Equal(t, gpuSampleTime, got[gpuUUID0].SampledAt, "order %v", order)
	}
}

func TestPerf_GPUUtilizationByUUID_Bounds(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	for _, v := range []float64{0, 100} {
		got := GPUUtilizationByUUID([]Metric{utilAt(dev, v, gpuSampleTime)})
		assert.Equal(t, v, got[gpuUUID0].Percent, "%v", v)
	}
}

func TestPerf_GPUUtilizationByUUID_MalformedMetric(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	tests := map[string]Metric{
		"nil":             nil,
		"NaN":             utilAt(dev, math.NaN(), gpuSampleTime),
		"+Inf":            utilAt(dev, math.Inf(1), gpuSampleTime),
		"-Inf":            utilAt(dev, math.Inf(-1), gpuSampleTime),
		"negative":        utilAt(dev, -0.1, gpuSampleTime),
		"over 100":        utilAt(dev, 100.1, gpuSampleTime),
		"zero time":       NewMetricAt(MetricGPUUtil, dev, 50, UnitPercent, time.Time{}),
		"wrong unit":      NewMetricAt(MetricGPUUtil, dev, 50, UnitBytes, gpuSampleTime),
		"not utilization": NewMetricAt(MetricGPUTemp, dev, 50, UnitPercent, gpuSampleTime),
	}
	for name, m := range tests {
		assert.Empty(t, GPUUtilizationByUUID([]Metric{m}), name)
	}
}

func TestPerf_GPUUtilizationByUUID_RequiresGPUDevice(t *testing.T) {
	for _, kind := range []DeviceKind{"", DeviceSystem, DeviceCPU, DeviceNet} {
		dev := Device{Kind: kind, ID: "uuid:" + gpuUUID0}
		assert.Empty(t, GPUUtilizationByUUID([]Metric{utilAt(dev, 50, gpuSampleTime)}), "%q", kind)
	}
}

func TestPerf_GPUUtilizationByUUID_Canonical(t *testing.T) {
	at := gpuSampleTime
	tests := map[string]string{
		gpuUUID0: gpuUUID0,
		"gpu-00000000-0000-0000-0000-000000000000": gpuUUID0,
		"GPU-ABCDEF01-ABCD-ABCD-ABCD-ABCDEFABCDEF": "GPU-abcdef01-abcd-abcd-abcd-abcdefabcdef",
		"  " + gpuUUID0 + "  ":                     gpuUUID0,
	}
	for in, want := range tests {
		got := GPUUtilizationByUUID([]Metric{utilAt(gpuDevice(in, 0), 50, at)})
		assert.Equal(t, want, onlyKey(t, got), "%q", in)
	}
}

func TestPerf_GPUUtilizationByUUID_MalformedUUID(t *testing.T) {
	tests := map[string]Device{
		"PCI only":             {Kind: DeviceGPU, ID: "pci:0000:05:00.0", Index: 0},
		"index only":           {Kind: DeviceGPU, ID: "nvidia-smi:0", Index: 0},
		"empty ID":             {Kind: DeviceGPU, Index: 0},
		"empty":                {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: ""},
		"gpu-foo":              {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "gpu-foo"},
		"abbreviated":          {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "GPU-6f0"},
		"short group":          {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "GPU-00000000-0000-0000-0000-00000000000"},
		"long group":           {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "GPU-00000000-0000-0000-0000-0000000000000"},
		"non hexadecimal":      {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "GPU-0000000g-0000-0000-0000-000000000000"},
		"missing dashes":       {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "GPU-00000000000000000000000000000000"},
		"mig instance":         {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "MIG-00000000-0000-0000-0000-000000000000"},
		"other vendor":         {Kind: DeviceGPU, ID: "uuid:00000000-0000-0000-0000-000000000001"},
		"bare vendor uuid":     {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "00000000-0000-0000-0000-000000000000"},
		"bare device ID":       {Kind: DeviceGPU, ID: gpuUUID0},
		"not available vendor": {Kind: DeviceGPU, ID: "pci:0000:05:00.0", VendorUUID: "[N/A]"},
	}
	for name, dev := range tests {
		assert.Empty(t, GPUUtilizationByUUID([]Metric{utilAt(dev, 50, gpuSampleTime)}), name)
	}
}

func TestPerf_GPUUtilizationByUUID_UUIDFallback(t *testing.T) {
	at := gpuSampleTime
	got := GPUUtilizationByUUID([]Metric{
		utilAt(Device{Kind: DeviceGPU, ID: "uuid:gpu-ABCDEF01-ABCD-ABCD-ABCD-ABCDEFABCDEF"}, 42, at),
	})
	assert.Equal(t, map[string]GPUUtilization{
		"GPU-abcdef01-abcd-abcd-abcd-abcdefabcdef": {Percent: 42, SampledAt: at},
	}, got)
}

func TestPerf_GPUUtilizationByUUID_VendorUUIDWins(t *testing.T) {
	dev := Device{Kind: DeviceGPU, ID: "uuid:" + gpuUUID1, VendorUUID: gpuUUID0}
	got := GPUUtilizationByUUID([]Metric{utilAt(dev, 42, gpuSampleTime)})
	require.Len(t, got, 1)
	assert.Contains(t, got, gpuUUID0)
}

func TestPerf_GPUUtilizationByUUID_MergesDevices(t *testing.T) {
	// one card seen by two monitors: a PCI identity with the vendor UUID and
	// a UUID-only identity, with different indexes
	older := Device{Kind: DeviceGPU, ID: "pci:0000:05:00.0", Index: 3, VendorUUID: gpuUUID0}
	newer := Device{Kind: DeviceGPU, ID: "uuid:" + gpuUUID0, Index: 0}
	at := gpuSampleTime.Add(time.Second)

	got := GPUUtilizationByUUID([]Metric{
		utilAt(older, 10, gpuSampleTime),
		utilAt(newer, 90, at),
	})
	assert.Equal(t, map[string]GPUUtilization{
		gpuUUID0: {Percent: 90, SampledAt: at},
	}, got)
}

func TestPerf_GPUUtilizationByUUID_MissingSensor(t *testing.T) {
	dev := gpuDevice(gpuUUID0, 0)
	got := GPUUtilizationByUUID([]Metric{
		NewMetricAt(MetricGPUTemp, dev, 65, UnitCelsius, gpuSampleTime),
		NewMetricAt(MetricGPUMemUsed, dev, 1024, UnitBytes, gpuSampleTime),
	})
	assert.Empty(t, got)
}

func onlyKey(t *testing.T, m map[string]GPUUtilization) string {
	t.Helper()
	require.Len(t, m, 1)
	for k := range m {
		return k
	}
	return ""
}
