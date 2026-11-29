package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func TestPerftool_DefaultFlags(t *testing.T) {
	conf, _, err := parseFlags(nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, conf.Every)
	assert.Empty(t, conf.Monitors, "auto mode")
}

func TestPerftool_Every(t *testing.T) {
	conf, _, err := parseFlags([]string{"-every", "10s"}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 10*time.Second, conf.Every)

	_, _, err = parseFlags([]string{"-every", "1s"}, io.Discard)
	assert.ErrorContains(t, err, "at least 5s")
}

func TestPerftool_Count(t *testing.T) {
	_, count, err := parseFlags(nil, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 0, count, "no limit by default")

	_, count, err = parseFlags([]string{"-count", "3"}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 3, count)

	conf, count, err := parseFlags([]string{"-config", writeConfig(t, "models: {}\n"), "-count", "2"}, io.Discard)
	require.NoError(t, err, "-count combines with -config")
	assert.Equal(t, 2, count)
	assert.Equal(t, 5*time.Second, conf.Every)

	_, _, err = parseFlags([]string{"-count", "-1"}, io.Discard)
	assert.ErrorContains(t, err, "negative")
}

func TestPerftool_Config(t *testing.T) {
	p := writeConfig(t, `
models: {}
performance:
  every: 15s
  monitors:
    - use: sysmon
`)
	conf, _, err := parseFlags([]string{"-config", p}, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, conf.Every)
	require.Len(t, conf.Monitors, 1)
	assert.Equal(t, config.MonitorSysmon, conf.Monitors[0].Use)
}

func TestPerftool_ConfigWithOtherFlags(t *testing.T) {
	p := writeConfig(t, "models: {}\n")
	for _, args := range [][]string{
		{"-config", p, "-every", "10s"},
		{"-every", "10s", "-config", p},
	} {
		_, _, err := parseFlags(args, io.Discard)
		assert.ErrorContains(t, err, "-config cannot be combined with -every", args)
	}
}

func TestPerftool_ConfigErrors(t *testing.T) {
	_, _, err := parseFlags([]string{"-config", filepath.Join(t.TempDir(), "missing.yaml")}, io.Discard)
	assert.Error(t, err)

	_, _, err = parseFlags([]string{"-config", writeConfig(t, "models: {}\nperformance:\n  disabled: true\n")}, io.Discard)
	assert.ErrorContains(t, err, "disabled")

	_, _, err = parseFlags([]string{"stray"}, io.Discard)
	assert.ErrorContains(t, err, "unexpected arguments")
}

func TestPerftool_PrintMonitors(t *testing.T) {
	var b bytes.Buffer
	printMonitors(&b, []perf.MonitorStatus{
		{Name: "sysmon", Every: 5 * time.Second},
		{Name: "lactd", Every: 30 * time.Second, RequiresActiveModel: true},
	})
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "sysmon")
	assert.Contains(t, lines[0], "every 5s")
	assert.NotContains(t, lines[0], "pauses while idle")
	assert.Contains(t, lines[1], "every 30s")
	assert.Contains(t, lines[1], "pauses while idle")
}

func TestPerftool_PrintStatus(t *testing.T) {
	monitors := []perf.MonitorStatus{
		{Name: "sysmon", Running: true},
		{Name: "rocm-smi", Pruned: true},
		{Name: "lactd", Running: true},
	}
	var b bytes.Buffer
	printStatus(&b, monitors, false)
	assert.Equal(t, "  running: sysmon, lactd; pruned: rocm-smi\n", b.String())

	b.Reset()
	printStatus(&b, monitors[:1], true)
	assert.Equal(t, "  running: sysmon (learning which monitors are needed)\n", b.String())
}

func TestPerftool_PrintMetrics(t *testing.T) {
	gpu := perf.Device{Kind: perf.DeviceGPU, ID: "pci:0000:03:00.0", Name: "R9700"}
	sys := perf.Device{Kind: perf.DeviceSystem, ID: "system"}
	var b bytes.Buffer
	printMetrics(&b, []perf.Metric{
		perf.NewMetric(perf.MetricGPUTemp, gpu, 65, perf.UnitCelsius),
		perf.NewMetric(perf.MetricMemUsed, sys, 2*1024*1024*1024, perf.UnitBytes),
	})
	out := b.String()
	assert.Less(t, strings.Index(out, "[system]"), strings.Index(out, "[pci:0000:03:00.0] R9700"), "system first")
	assert.Contains(t, out, "65.0°C")
	assert.Contains(t, out, "2048 MiB")

	b.Reset()
	printMetrics(&b, nil)
	assert.Contains(t, b.String(), "no readings yet")
}
