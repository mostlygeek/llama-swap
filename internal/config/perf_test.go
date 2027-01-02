package config

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPerformanceConfig_Defaults(t *testing.T) {
	content := `
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	// When performance section is missing, defaults should be applied
	assert.False(t, config.Performance.Disabled)
	assert.Equal(t, 5*time.Second, config.Performance.Every)
}

func TestPerformanceConfig_CustomValues(t *testing.T) {
	content := `
performance:
  enable: true
  every: 30s
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	assert.False(t, config.Performance.Disabled)
	assert.Equal(t, 30*time.Second, config.Performance.Every)
}

func TestPerformanceConfig_Disabled(t *testing.T) {
	content := `
performance:
  disabled: true
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	assert.True(t, config.Performance.Disabled)
	// Duration defaults should still apply
	assert.Equal(t, 5*time.Second, config.Performance.Every)
}

func TestPerformanceConfig_PartialValues(t *testing.T) {
	content := `
performance:
  every: 10s
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	// enable should default to true
	assert.False(t, config.Performance.Disabled)
	assert.Equal(t, 10*time.Second, config.Performance.Every)
}

func TestPerformanceConfig_InvalidEvery(t *testing.T) {
	content := `
performance:
  every: 4s
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	_, err := LoadConfigFromReader(strings.NewReader(content))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "every must be at least 5s")
}

func TestPerformanceConfig_ComplexDurations(t *testing.T) {
	content := `
performance:
  every: 1m30s
models:
  model1:
    cmd: path/to/cmd --port ${PORT}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	assert.NoError(t, err)

	assert.Equal(t, 90*time.Second, config.Performance.Every)
}

func TestPerformanceConfig_MonitorsDefaultEmpty(t *testing.T) {
	config, err := LoadConfigFromReader(strings.NewReader("models: {}\n"))
	assert.NoError(t, err)
	assert.Empty(t, config.Performance.Monitors)
	// monitors pause while no model is loaded unless disableIdlePause is set
	p := config.Performance
	assert.False(t, p.DisableIdlePause)
	assert.True(t, p.MonitorRequiresActiveModel(MonitorConfig{Use: MonitorNvidiaSmi, Settings: &NvidiaSmiSettings{}}))
}

func TestPerformanceConfig_Monitors(t *testing.T) {
	content := `
performance:
  every: 10s
  disableIdlePause: true
  monitors:
    - use: sysmon
      settings:
        disableIdlePause: false
    - use: nvidia-smi
      settings:
        path: /usr/bin/nvidia-smi
    - use: lactd
      settings:
        every: 30s
        socket: /run/lactd.sock
    - use: rocm-smi
      settings:
models: {}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	require.NoError(t, err)

	p := config.Performance
	require.Len(t, p.Monitors, 4)
	assert.True(t, p.DisableIdlePause)

	assert.Equal(t, MonitorSysmon, p.Monitors[0].Use)
	assert.IsType(t, &SysmonSettings{}, p.Monitors[0].Settings)
	assert.True(t, p.MonitorRequiresActiveModel(p.Monitors[0]))
	assert.Equal(t, 10*time.Second, p.MonitorEvery(p.Monitors[0]))

	nv, ok := p.Monitors[1].Settings.(*NvidiaSmiSettings)
	require.True(t, ok)
	assert.Equal(t, "/usr/bin/nvidia-smi", nv.Path)
	assert.False(t, p.MonitorRequiresActiveModel(p.Monitors[1]))

	lact, ok := p.Monitors[2].Settings.(*LactdSettings)
	require.True(t, ok)
	assert.Equal(t, "/run/lactd.sock", lact.Socket)
	assert.Equal(t, 30*time.Second, p.MonitorEvery(p.Monitors[2]))

	// an empty settings block is the zero value
	assert.Equal(t, &RocmSmiSettings{}, p.Monitors[3].Settings)
}

func TestPerformanceConfig_SysfsAndXpuSmiMonitors(t *testing.T) {
	content := `
performance:
  monitors:
    - use: sysfs
    - use: xpu-smi
      settings:
        path: /opt/xpu/xpu-smi
models: {}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	require.NoError(t, err)

	m := config.Performance.Monitors
	require.Len(t, m, 2)
	assert.Equal(t, &SysfsSettings{}, m[0].Settings)
	assert.Equal(t, &XpuSmiSettings{Path: "/opt/xpu/xpu-smi"}, m[1].Settings)

	_, err = LoadConfigFromReader(strings.NewReader("performance:\n  monitors:\n    - use: sysfs\n      settings:\n        path: /x\nmodels: {}\n"))
	assert.ErrorContains(t, err, "path")
}

func TestPerformanceConfig_DmonMonitor(t *testing.T) {
	content := `
performance:
  monitors:
    - use: dmon
      settings:
        path: /opt/nvidia/bin/nvidia-smi
        every: 10s
        disableIdlePause: true
models: {}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	require.NoError(t, err)

	m := config.Performance.Monitors
	require.Len(t, m, 1)
	ds := m[0].Settings.(*DmonSettings)
	assert.Equal(t, "/opt/nvidia/bin/nvidia-smi", ds.Path)
	assert.Equal(t, 10*time.Second, ds.Every)
	require.NotNil(t, ds.DisableIdlePause)
	assert.True(t, *ds.DisableIdlePause)

	// dmon does not accept sysfs-only settings
	_, err = LoadConfigFromReader(strings.NewReader("performance:\n  monitors:\n    - use: dmon\n      settings:\n        root: /sys\nmodels: {}\n"))
	assert.ErrorContains(t, err, "root")
}

func TestPerformanceConfig_MonitorErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"unknown monitor", "- use: nope", `unknown monitor "nope"`},
		{"missing use", "- settings: {}", "missing `use`"},
		{"unknown key", "- use: sysmon\n    extra: 1", "unknown monitor key"},
		{"unknown setting", "- use: sysmon\n    settings:\n      path: /x", `invalid settings for monitor "sysmon"`},
		{"wrong type", "- use: lactd\n    settings:\n      socket: [a]", `invalid settings for monitor "lactd"`},
		{"not a mapping", "- sysmon", "must be a mapping"},
		{"duplicate", "- use: sysmon\n  - use: sysmon", "listed more than once"},
		{"every too short", "- use: ioreg\n    settings:\n      every: 1s", "every must be at least 5s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := "performance:\n  monitors:\n  " + tt.yaml + "\nmodels: {}\n"
			_, err := LoadConfigFromReader(strings.NewReader(content))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestPerformanceConfig_NewMonitorConfig(t *testing.T) {
	for _, name := range MonitorNames() {
		mc, err := NewMonitorConfig(name)
		require.NoError(t, err, name)
		assert.Equal(t, name, mc.Use)
		assert.NotNil(t, mc.Settings)
	}
	_, err := NewMonitorConfig("nope")
	assert.Error(t, err)
}

func TestPerformanceConfig_TestdataSmiMonitor(t *testing.T) {
	content := `
performance:
  monitors:
    - use: testdata-smi
      settings:
        gpus: 2
        name: Fake
        vramGiB: 16
        scenario: split
        omit: [gpu.fan]
        backfill: false
        seed: 7
models: {}
`
	config, err := LoadConfigFromReader(strings.NewReader(content))
	require.NoError(t, err)
	backfill := false
	assert.Equal(t, &TestdataSmiSettings{
		GPUs: 2, Name: "Fake", VRAM: 16, Scenario: "split",
		Omit: []string{"gpu.fan"}, Backfill: &backfill, Seed: 7,
	}, config.Performance.Monitors[0].Settings)
}
