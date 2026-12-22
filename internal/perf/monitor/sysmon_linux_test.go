package monitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/shirou/gopsutil/v4/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// collectSysmonFixture runs sysmon against the /proc files in
// testdata/sysmon/<machine> and returns its metrics by device. CPU usage is
// the change between stat.prev and stat.
func collectSysmonFixture(t *testing.T, machine string) map[string][]perf.Metric {
	t.Helper()
	dir := "sysmon/" + machine
	// gopsutil reads /proc from HOST_PROC, set through the context
	procRoot := t.TempDir()
	for _, name := range []string{"meminfo", "vmstat", "loadavg", "net/dev", "stat.prev"} {
		writeFiles(t, procRoot, map[string]string{name: readFixture(t, dir+"/"+name)})
	}
	require.NoError(t, os.Rename(filepath.Join(procRoot, "stat.prev"), filepath.Join(procRoot, "stat")))
	ctx := context.WithValue(context.Background(), common.EnvKey,
		common.EnvMap{common.HostProcEnvKey: procRoot})

	s := NewSysmon()
	first, err := s.Collect(ctx)
	require.NoError(t, err)
	for _, m := range first {
		require.NotEqual(t, perf.DeviceCPU, m.Device().Kind, "the first reading has no CPU usage")
	}
	writeFiles(t, procRoot, map[string]string{"stat": readFixture(t, dir+"/stat")})
	metrics, err := s.Collect(ctx)
	require.NoError(t, err)
	return byDevice(metrics)
}

// sysmonCores counts the CPU devices and checks each one's usage is a
// percentage.
func sysmonCores(t *testing.T, devices map[string][]perf.Metric) int {
	t.Helper()
	cores := 0
	for id, ms := range devices {
		if ms[0].Device().Kind != perf.DeviceCPU {
			continue
		}
		cores++
		util := byName(t, ms)[perf.MetricCPUUtil]
		assert.True(t, util >= 0 && util <= 100, "%s: %v", id, util)
	}
	return cores
}

// sysmonSystemExact asserts the fixture's exact system metrics after pulling
// the disk readings out: they read the real filesystem, so only their presence
// and sanity can be checked.
func sysmonSystemExact(t *testing.T, ms []perf.Metric, want map[string]float64) {
	t.Helper()
	got := byName(t, ms)
	disk := map[string]float64{}
	for _, name := range []string{perf.MetricDiskTotal, perf.MetricDiskFree} {
		if v, ok := got[name]; ok {
			disk[name] = v
			delete(got, name)
		}
	}
	assert.Equal(t, want, got, "system metrics (disk excluded)")

	assert.NotEmpty(t, disk[perf.MetricDiskTotal], "disk.total should be present")
	assert.NotEmpty(t, disk[perf.MetricDiskFree], "disk.free should be present")
	assert.LessOrEqual(t, disk[perf.MetricDiskFree], disk[perf.MetricDiskTotal], "disk.free must not exceed disk.total")
}

func TestSysmon_StrixHaloR9700(t *testing.T) {
	devices := collectSysmonFixture(t, "strix-halo-r9700")
	assert.Equal(t, 32, sysmonCores(t, devices))

	const kib = 1024
	sysmonSystemExact(t, devices["system"], map[string]float64{
		perf.MetricMemTotal:     128799464 * kib,
		perf.MetricMemUsed:      (128799464 - 125579352) * kib, // total - available
		perf.MetricMemFree:      97761528 * kib,
		perf.MetricMemAvailable: 125579352 * kib,
		perf.MetricSwapTotal:    8388604 * kib,
		perf.MetricSwapUsed:     (8388604 - 7931844) * kib,
		perf.MetricLoad1:        0.18,
		perf.MetricLoad5:        0.16,
		perf.MetricLoad15:       0.11,
	})

	assert.NotContains(t, devices, "net:lo")
	assert.Equal(t, map[string]float64{
		perf.MetricNetRecv: 70433110104,
		perf.MetricNetSent: 7630774238,
	}, byName(t, devices["net:enp191s0"]))
	assert.Contains(t, devices, "net:wlp192s0")
}

func TestSysmon_P40RTX3090(t *testing.T) {
	devices := collectSysmonFixture(t, "p40-3090")
	assert.Equal(t, 44, sysmonCores(t, devices))

	const kib = 1024
	sysmonSystemExact(t, devices["system"], map[string]float64{
		perf.MetricMemTotal:     131798516 * kib,
		perf.MetricMemUsed:      (131798516 - 128968556) * kib, // total - available
		perf.MetricMemFree:      128390496 * kib,
		perf.MetricMemAvailable: 128968556 * kib,
		perf.MetricSwapTotal:    8388604 * kib,
		perf.MetricSwapUsed:     0,
		perf.MetricLoad1:        0.19,
		perf.MetricLoad5:        0.12,
		perf.MetricLoad15:       0.07,
	})

	assert.NotContains(t, devices, "net:lo")
	assert.Equal(t, map[string]float64{
		perf.MetricNetRecv: 40157900478,
		perf.MetricNetSent: 7108672715,
	}, byName(t, devices["net:eno1"]))
}
