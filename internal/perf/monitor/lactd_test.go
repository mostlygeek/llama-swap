package monitor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveLact answers LACT requests on a unix socket with canned responses.
func serveLact(t *testing.T, devices string, stats map[string]string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	dir, err := os.MkdirTemp("", "lact")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "lactd.sock")

	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadBytes('\n')
					if err != nil {
						return
					}
					var req struct {
						Command string `json:"command"`
						Args    struct {
							ID string `json:"id"`
						} `json:"args"`
					}
					json.Unmarshal(line, &req)
					data := devices
					if req.Command == "device_stats" {
						data = stats[req.Args.ID]
					}
					conn.Write([]byte(`{"status":"ok","data":` + data + "}\n"))
				}
			}()
		}
	}()
	return socket
}

func TestLactd_Collect(t *testing.T) {
	socket := serveLact(t,
		`[{"id":"1002:744C-1EAE:7905-0000:03:00.0","name":"RX 7900 XTX"},{"id":"llvmpipe","name":"software"}]`,
		map[string]string{
			"1002:744C-1EAE:7905-0000:03:00.0": `{"fan":{"pwm_current":51},"vram":{"total":25753026560,"used":1073741824},"power":{"average":0,"current":55.5},"temps":{"edge":{"current":41},"junction":{"current":45},"mem":{"current":50}},"busy_percent":7}`,
			"llvmpipe":                         `{"vram":{"total":0}}`,
		})

	metrics, err := NewLactd(config.LactdSettings{Socket: socket}).Collect(context.Background())
	require.NoError(t, err)

	devices := byDevice(metrics)
	require.Len(t, devices, 1, "the device without VRAM is skipped")
	gpu := devices["pci:0000:03:00.0"]
	require.NotEmpty(t, gpu)
	assert.Equal(t, "RX 7900 XTX", gpu[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUMemTotal: 25753026560,
		perf.MetricGPUMemUsed:  1073741824,
		perf.MetricGPUUtil:     7,
		perf.MetricGPUFan:      20,
		perf.MetricGPUPower:    55.5, // average is 0, so current is used
		perf.MetricGPUTemp:     41,
		perf.MetricGPUMemTemp:  50,
	}, byName(t, gpu))
}

func TestLactd_CollectNoSocket(t *testing.T) {
	_, err := NewLactd(config.LactdSettings{Socket: filepath.Join(t.TempDir(), "missing.sock")}).Collect(context.Background())
	assert.Error(t, err)
}

func TestLactd_CoreTemp(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	temp, ok := lactCoreTemp(map[string]lactTemp{"junction": {f(60)}, "mem": {f(70)}})
	assert.True(t, ok)
	assert.Equal(t, 60.0, temp)

	temp, ok = lactCoreTemp(map[string]lactTemp{"hotspot": {f(61)}, "VRAM": {f(70)}})
	assert.True(t, ok)
	assert.Equal(t, 61.0, temp)

	_, ok = lactCoreTemp(map[string]lactTemp{"a": {f(1)}, "b": {f(2)}})
	assert.False(t, ok, "ambiguous sensors are not guessed")
}

// collectLactFixture serves testdata/lactd/<machine>.json on a fake LACT
// socket and returns what the monitor collects, by device.
func collectLactFixture(t *testing.T, machine string) map[string][]perf.Metric {
	t.Helper()
	var fixture struct {
		ListDevices json.RawMessage            `json:"list_devices"`
		DeviceStats map[string]json.RawMessage `json:"device_stats"`
	}
	require.NoError(t, json.Unmarshal([]byte(readFixture(t, "lactd/"+machine+".json")), &fixture))
	// LACT replies are one line each
	compact := func(raw json.RawMessage) string {
		var b bytes.Buffer
		require.NoError(t, json.Compact(&b, raw))
		return b.String()
	}
	stats := make(map[string]string)
	for id, s := range fixture.DeviceStats {
		stats[id] = compact(s)
	}
	socket := serveLact(t, compact(fixture.ListDevices), stats)

	metrics, err := NewLactd(config.LactdSettings{Socket: socket}).Collect(context.Background())
	require.NoError(t, err)
	return byDevice(metrics)
}

func TestLactd_StrixHaloR9700(t *testing.T) {
	devices := collectLactFixture(t, "strix-halo-r9700")
	require.Len(t, devices, 2)

	r9700 := devices["pci:0000:05:00.0"]
	require.NotEmpty(t, r9700)
	pwm := 76.0
	assert.Equal(t, "AMD Radeon AI PRO R9700", r9700[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:       22,
		perf.MetricGPUMemTemp:    20,
		perf.MetricGPUFan:        pwm / 255 * 100,
		perf.MetricGPUPower:      11,
		perf.MetricGPUPowerLimit: 225,
		perf.MetricGPUUtil:       3,
		perf.MetricGPUMemUsed:    59949056,
		perf.MetricGPUMemTotal:   34208743424,
	}, byName(t, r9700))

	apu := devices["pci:0000:c2:00.0"]
	require.NotEmpty(t, apu)
	assert.Equal(t, "Radeon 8060S Graphics", apu[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     37,
		perf.MetricGPUPower:    8.048,
		perf.MetricGPUUtil:     0,
		perf.MetricGPUMemUsed:  163246080,
		perf.MetricGPUMemTotal: 536870912, // the carveout only
	}, byName(t, apu))
}

func TestLactd_P40RTX3090(t *testing.T) {
	// LACT 0.9.0 on the NVIDIA driver: the 3090s report a VRAM sensor, which
	// nvidia-smi reports as N/A on GeForce cards; the P40s have no fan
	devices := collectLactFixture(t, "p40-3090")
	require.Len(t, devices, 4)

	const vram = 25769803776
	p40 := devices["pci:0000:05:00.0"]
	require.NotEmpty(t, p40)
	assert.Equal(t, "Tesla P40", p40[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:       27,
		perf.MetricGPUPower:      9.623,
		perf.MetricGPUPowerLimit: 250,
		perf.MetricGPUUtil:       0,
		perf.MetricGPUMemUsed:    0,
		perf.MetricGPUMemTotal:   vram,
	}, byName(t, p40))

	rtx := devices["pci:0000:09:00.0"]
	require.NotEmpty(t, rtx)
	pwm := 104.0
	assert.Equal(t, "NVIDIA GeForce RTX 3090", rtx[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:       25, // "GPU", not "GPU Hotspot"
		perf.MetricGPUMemTemp:    28,
		perf.MetricGPUFan:        pwm / 255 * 100,
		perf.MetricGPUPower:      13.054,
		perf.MetricGPUPowerLimit: 350,
		perf.MetricGPUUtil:       0,
		perf.MetricGPUMemUsed:    0,
		perf.MetricGPUMemTotal:   vram,
	}, byName(t, rtx))

	assert.Contains(t, devices, "pci:0000:06:00.0")
	assert.Contains(t, devices, "pci:0000:0a:00.0")
}

func TestLactd_CancelDuringRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	dir, err := os.MkdirTemp("", "lact")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	require.NoError(t, err)
	defer ln.Close()
	require.NoError(t, ln.SetDeadline(time.Now().Add(3*time.Second)))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := NewLactd(config.LactdSettings{Socket: socket}).Collect(ctx)
		done <- err
	}()
	conn, err := ln.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err = bufio.NewReader(conn).ReadBytes('\n')
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancel waited for the LACT socket deadline")
	}
}
