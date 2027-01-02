package monitor

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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

func TestMonitor_StreamPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	writeCLI := func(t *testing.T, script string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "monitor")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755))
		return path
	}
	t.Run("long record", func(t *testing.T) {
		path := writeCLI(t, `
case "$1" in
  --query-gpu=uuid,pci.bus_id) exit 0 ;;
esac
echo "invalid sample" >&2
head -c 65536 /dev/zero
exec sleep 5
`)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		m := NewNvidiaSmi(config.NvidiaSmiSettings{Path: path})
		err := m.Stream(ctx, time.Second, func([]perf.Metric) {})
		require.NoError(t, ctx.Err(), "stream did not report a failed read before the deadline")
		require.ErrorIs(t, err, bufio.ErrTooLong)
		require.ErrorContains(t, err, "invalid sample")
	})
	t.Run("cancel with inherited pipes", func(t *testing.T) {
		path := writeCLI(t, `
sleep 4 &
echo '{"gpu_usage": 37}'
wait
`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m := NewMactop(config.MactopSettings{Path: path})
		done := make(chan error, 1)
		go func() {
			done <- m.Stream(ctx, time.Second, func([]perf.Metric) { cancel() })
		}()
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("no sample")
		}
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Error("cancel waited for a descendant's pipes")
			<-done
		}
	})
}

func TestMonitor_QueryPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "ioreg")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Run("inherited output", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 3 &\nexit 0\n"), 0o755))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		_, err := NewIoreg().Collect(ctx)
		require.NoError(t, ctx.Err(), "waited for a descendant's pipes")
		require.ErrorIs(t, err, exec.ErrWaitDelay)
	})
	t.Run("earlier deadline", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 3\n"), 0o755))
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := readNvidiaBusIDs(ctx, path)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestMonitor_StreamStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	path := filepath.Join(t.TempDir(), "monitor")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+`
printf 'startup' >&2
head -c 65536 /dev/zero >&2
printf 'stopped' >&2
echo '{"gpu_usage": 37}'
exit 17
`), 0o755))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	m := NewMactop(config.MactopSettings{Path: path})
	var received bool
	err := m.Stream(ctx, time.Second, func([]perf.Metric) { received = true })
	require.NoError(t, ctx.Err())
	require.True(t, received)
	require.Error(t, err)
	require.Less(t, len(err.Error()), 4300)
	require.ErrorContains(t, err, "startup")
	require.ErrorContains(t, err, "61454 bytes omitted")
	require.ErrorContains(t, err, "stopped")
}

func TestMonitor_StderrChunks(t *testing.T) {
	input := strings.Repeat("0123456789abcdefg", 800)
	for _, step := range []int{1, 63, 2048, 4096, len(input)} {
		var stderr streamStderr
		for start := 0; start < len(input); start += step {
			end := min(start+step, len(input))
			n, err := stderr.Write([]byte(input[start:end]))
			require.NoError(t, err)
			require.Equal(t, end-start, n)
			if end <= 4096 && (end == step || end == 4096) {
				require.Equal(t, input[:end], stderr.String())
			}
		}
		require.Equal(t, input[:2048]+" ... [9504 bytes omitted] ... "+input[len(input)-2048:], stderr.String())
	}
}
