package monitor

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMonitor_NewForEveryName(t *testing.T) {
	for _, name := range config.MonitorNames() {
		mc, err := config.NewMonitorConfig(name)
		require.NoError(t, err)
		m, err := New(config.PerformanceConfig{}, mc, logmon.New())
		if name == config.MonitorD3dkmt && runtime.GOOS != "windows" {
			assert.Error(t, err)
			continue
		}
		require.NoError(t, err, name)
		assert.Equal(t, name, m.Name())
		_, collector := m.(perf.Collector)
		_, streamer := m.(perf.Streamer)
		assert.True(t, collector || streamer, name)
	}
}

func TestMonitor_NewUnknownSettings(t *testing.T) {
	_, err := New(config.PerformanceConfig{}, config.MonitorConfig{Use: "x"}, logmon.New())
	assert.Error(t, err)
}

func TestMonitor_Schedule(t *testing.T) {
	perfConf := config.PerformanceConfig{Every: 10 * time.Second}
	newMon := func(mc config.MonitorConfig) perf.Monitor {
		t.Helper()
		m, err := New(perfConf, mc, logmon.New())
		require.NoError(t, err)
		return m
	}

	// GPU monitors follow the global settings, and pause while idle by
	// default
	lactd, _ := config.NewMonitorConfig(config.MonitorLactd)
	m := newMon(lactd)
	assert.Equal(t, 10*time.Second, m.Every())
	assert.True(t, m.RequiresActiveModel())

	// ... unless their own settings override them
	yes := true
	lactd.Settings.(*config.LactdSettings).Every = 30 * time.Second
	lactd.Settings.(*config.LactdSettings).DisableIdlePause = &yes
	m = newMon(lactd)
	assert.Equal(t, 30*time.Second, m.Every())
	assert.False(t, m.RequiresActiveModel())

	// sysmon never wakes a GPU, so it does not pause by default
	sysmon, _ := config.NewMonitorConfig(config.MonitorSysmon)
	m = newMon(sysmon)
	assert.Equal(t, 10*time.Second, m.Every())
	assert.False(t, m.RequiresActiveModel())

	// ... but follows its own setting
	no := false
	sysmon.Settings.(*config.SysmonSettings).DisableIdlePause = &no
	assert.True(t, newMon(sysmon).RequiresActiveModel())

	// the global disableIdlePause keeps GPU monitors running
	perfConf.DisableIdlePause = true
	lactd, _ = config.NewMonitorConfig(config.MonitorLactd)
	assert.False(t, newMon(lactd).RequiresActiveModel())
}

func TestMonitor_MissingCLI(t *testing.T) {
	_, err := NewRocmSmi(config.RocmSmiSettings{Path: "/nonexistent/rocm-smi"}).Collect(context.Background())
	assert.Error(t, err)
	err = NewNvidiaSmi(config.NvidiaSmiSettings{Path: "/nonexistent/nvidia-smi"}).Stream(context.Background(), 0, func([]perf.Metric) {})
	assert.Error(t, err)
	_, err = NewXpuSmi(config.XpuSmiSettings{Path: "/nonexistent/xpu-smi"}).Collect(context.Background())
	assert.Error(t, err)
}

func TestSysmon_Collect(t *testing.T) {
	s := NewSysmon()
	metrics, err := s.Collect(context.Background())
	require.NoError(t, err)
	for _, m := range metrics {
		assert.NotEqual(t, perf.MetricCPUUtil, m.Name(), "the first CPU reading is left out")
	}

	metrics, err = s.Collect(context.Background())
	require.NoError(t, err)
	kinds := make(map[perf.DeviceKind]bool)
	names := make(map[string]bool)
	for _, m := range metrics {
		kinds[m.Device().Kind] = true
		names[m.Name()] = true
	}
	assert.True(t, kinds[perf.DeviceCPU])
	assert.True(t, names[perf.MetricCPUUtil])
	assert.True(t, names[perf.MetricMemTotal])
	assert.True(t, names[perf.MetricMemUsed])
}
