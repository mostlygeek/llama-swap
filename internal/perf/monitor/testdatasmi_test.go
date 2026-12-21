package monitor

import (
	"context"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTestdataSmi_Settings(t *testing.T) {
	for _, s := range []config.TestdataSmiSettings{
		{GPUs: 17},
		{GPUs: -1},
		{VRAM: 0.5},
		{Scenario: "busy"},
		{Omit: []string{"cpu.util"}},
	} {
		_, err := NewTestdataSmi(s)
		assert.Error(t, err, "%+v", s)
	}
}

func TestTestdataSmi_Collect(t *testing.T) {
	m, err := NewTestdataSmi(config.TestdataSmiSettings{GPUs: 3, Scenario: TestdataMixed, Omit: []string{perf.MetricGPUFan}})
	require.NoError(t, err)
	metrics, err := m.Collect(context.Background())
	require.NoError(t, err)

	devices := byDevice(metrics)
	require.Len(t, devices, 3)
	for id, ms := range devices {
		assert.Contains(t, id, "pci:00ff:")
		values := byName(t, ms)
		assert.NotContains(t, values, perf.MetricGPUFan)
		assert.Len(t, values, 7)
		assert.Equal(t, 24.0*1024*mib, values[perf.MetricGPUMemTotal])
		assert.LessOrEqual(t, values[perf.MetricGPUMemUsed], values[perf.MetricGPUMemTotal])
		assert.True(t, values[perf.MetricGPUUtil] >= 0 && values[perf.MetricGPUUtil] <= 100)
		assert.Greater(t, values[perf.MetricGPUPower], 0.0)
		assert.Equal(t, testdataTDP, values[perf.MetricGPUPowerLimit])
	}
}

func TestTestdataSmi_Scenarios(t *testing.T) {
	// over an hour, idle never loads a model, single only uses GPU 0 and
	// split keeps both GPUs equally loaded
	busy := func(scenario string) map[int]int {
		m, err := NewTestdataSmi(config.TestdataSmiSettings{GPUs: 2, Scenario: scenario})
		require.NoError(t, err)
		end := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC)
		out := map[int]int{}
		for _, reading := range m.Backfill(end.Add(-time.Hour), end, 5*time.Second) {
			for _, metric := range reading {
				if metric.Name() == perf.MetricGPUMemUsed && metric.Value() > 2*1024*mib {
					out[metric.Device().Index]++
				}
			}
		}
		return out
	}
	assert.Empty(t, busy(TestdataIdle))
	single := busy(TestdataSingle)
	assert.NotZero(t, single[0])
	assert.Zero(t, single[1])
	split := busy(TestdataSplit)
	assert.NotZero(t, split[0])
	assert.Equal(t, split[0], split[1])
}

func TestTestdataSmi_Backfill(t *testing.T) {
	m, err := NewTestdataSmi(config.TestdataSmiSettings{})
	require.NoError(t, err)
	end := time.Now()
	readings := m.Backfill(end.Add(-time.Minute), end, 5*time.Second)
	require.Len(t, readings, 12)
	assert.Equal(t, end.Add(-time.Minute), readings[0][0].Time())

	off := false
	m, err = NewTestdataSmi(config.TestdataSmiSettings{Backfill: &off})
	require.NoError(t, err)
	assert.Nil(t, m.Backfill(end.Add(-time.Minute), end, 5*time.Second))
}
