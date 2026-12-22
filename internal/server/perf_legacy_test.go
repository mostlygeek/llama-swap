package server

import (
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSeriesToLegacySnapshots_System(t *testing.T) {
	sys := perf.Device{Kind: perf.DeviceSystem, ID: "system", Name: "system"}
	core0 := perf.Device{Kind: perf.DeviceCPU, ID: "cpu:0", Index: 0, Name: "core 0"}
	core1 := perf.Device{Kind: perf.DeviceCPU, ID: "cpu:1", Index: 1, Name: "core 1"}
	t0 := time.Unix(1000, 0)
	t1 := time.Unix(1015, 0)

	history := []perf.Metric{
		perf.NewMetricAt(perf.MetricMemTotal, sys, 16<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricMemUsed, sys, 8<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricMemFree, sys, 8<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricDiskTotal, sys, 500<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricDiskFree, sys, 100<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricLoad1, sys, 1.5, perf.UnitNone, t0),
		perf.NewMetricAt(perf.MetricCPUUtil, core0, 12.5, perf.UnitPercent, t1),
		perf.NewMetricAt(perf.MetricCPUUtil, core1, 87.5, perf.UnitPercent, t1),
		perf.NewMetricAt(perf.MetricMemUsed, sys, 9<<30, perf.UnitBytes, t1),
	}

	resp := seriesToLegacySnapshots(history)
	sysStats := resp["sys_stats"].([]legacySysStat)
	require.Len(t, sysStats, 2, "one snapshot per system tick")

	first := sysStats[0]
	assert.Equal(t, 16384, first.MemTotalMB)
	assert.Equal(t, 8192, first.MemUsedMB)
	assert.Equal(t, 1.5, first.LoadAvg1)
	assert.Equal(t, 512000, first.DiskTotalMB)
	assert.Equal(t, 102400, first.DiskFreeMB)

	second := sysStats[1]
	require.Len(t, second.CpuUtilPerCore, 2)
	assert.InDelta(t, 12.5, second.CpuUtilPerCore[0], 1e-9)
	assert.InDelta(t, 87.5, second.CpuUtilPerCore[1], 1e-9)
	assert.Equal(t, 9216, second.MemUsedMB)
}

func TestSeriesToLegacySnapshots_GPU(t *testing.T) {
	gpu := perf.Device{Kind: perf.DeviceGPU, ID: "gpu:0", Index: 0, Name: "Test GPU"}
	t0 := time.Unix(2000, 0)

	history := []perf.Metric{
		perf.NewMetricAt(perf.MetricGPUUtil, gpu, 42, perf.UnitPercent, t0),
		perf.NewMetricAt(perf.MetricGPUMemUsed, gpu, 4<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricGPUMemTotal, gpu, 24<<30, perf.UnitBytes, t0),
		perf.NewMetricAt(perf.MetricGPUTemp, gpu, 61, perf.UnitCelsius, t0),
		perf.NewMetricAt(perf.MetricGPUPower, gpu, 180.5, perf.UnitWatts, t0),
	}

	resp := seriesToLegacySnapshots(history)
	gpuStats := resp["gpu_stats"].([]legacyGpuStat)
	require.Len(t, gpuStats, 1)
	g := gpuStats[0]
	assert.Equal(t, 42.0, g.GpuUtilPct)
	assert.Equal(t, 4096, g.MemUsedMB)
	assert.Equal(t, 24576, g.MemTotalMB)
	assert.InDelta(t, 16.67, g.MemUtilPct, 0.01, "derived mem utilization")
	assert.Equal(t, 61, g.TempC)
	assert.InDelta(t, 180.5, g.PowerDrawW, 1e-9)
	assert.Equal(t, "Test GPU", g.Name)
}

// Later readings for a GPU must not overwrite earlier ticks: gpu_stats is a
// per-GPU-per-tick time series (the fleet sparklines and the Performance
// page's GPU charts render it as history).
func TestSeriesToLegacySnapshots_GPUTimeSeries(t *testing.T) {
	gpuA := perf.Device{Kind: perf.DeviceGPU, ID: "gpu:0", Index: 0, Name: "GPU A"}
	gpuB := perf.Device{Kind: perf.DeviceGPU, ID: "gpu:1", Index: 1, Name: "GPU B"}
	t0 := time.Unix(3000, 0)
	t1 := time.Unix(3015, 0)

	history := []perf.Metric{
		perf.NewMetricAt(perf.MetricGPUUtil, gpuA, 10, perf.UnitPercent, t0),
		perf.NewMetricAt(perf.MetricGPUTemp, gpuA, 48, perf.UnitCelsius, t0),
		perf.NewMetricAt(perf.MetricGPUUtil, gpuB, 30, perf.UnitPercent, t0),
		perf.NewMetricAt(perf.MetricGPUTemp, gpuB, 55, perf.UnitCelsius, t0),
		perf.NewMetricAt(perf.MetricGPUUtil, gpuA, 65, perf.UnitPercent, t1),
		perf.NewMetricAt(perf.MetricGPUTemp, gpuA, 62, perf.UnitCelsius, t1),
		perf.NewMetricAt(perf.MetricGPUUtil, gpuB, 45, perf.UnitPercent, t1),
		perf.NewMetricAt(perf.MetricGPUTemp, gpuB, 70, perf.UnitCelsius, t1),
	}

	resp := seriesToLegacySnapshots(history)
	gpuStats := resp["gpu_stats"].([]legacyGpuStat)
	require.Len(t, gpuStats, 4, "one snapshot per GPU per tick")
	// time order first, stable device order within a tick
	assert.Equal(t, t0.Unix(), gpuStats[0].Timestamp.Unix())
	assert.Equal(t, t0.Unix(), gpuStats[1].Timestamp.Unix())
	assert.Equal(t, t1.Unix(), gpuStats[2].Timestamp.Unix())
	assert.Equal(t, t1.Unix(), gpuStats[3].Timestamp.Unix())
	assert.Equal(t, 0, gpuStats[0].ID)
	assert.Equal(t, 1, gpuStats[1].ID)
	assert.Equal(t, 10.0, gpuStats[0].GpuUtilPct)
	assert.Equal(t, 48, gpuStats[0].TempC)
	assert.Equal(t, 55, gpuStats[1].TempC)
	assert.Equal(t, 65.0, gpuStats[2].GpuUtilPct)
	assert.Equal(t, 62, gpuStats[2].TempC)
	assert.Equal(t, 70, gpuStats[3].TempC)
}
