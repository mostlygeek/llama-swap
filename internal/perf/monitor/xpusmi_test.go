package monitor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXpuSmi_ParseArcProB70(t *testing.T) {
	// xpu-smi 2.0.0, Intel Arc Pro B70 (from PR #914), extra columns ignored
	out := `# XPU-SMI version: 2.0.0.20250225
index,name,uuid,temperature.gpu,temperature.memory,power.draw,utilization.gpu,utilization.compute,memory.used,memory.total,fan.speed
0,Intel(R) Arc(TM) Pro B70 Graphics,00000000-0000-0000-0000-000000000001,57.00,56.00,140.31,22.22,99.99,23997.9140625,32656,N/A
`
	metrics, err := ParseXpuSmiCSV(out, nil)
	require.NoError(t, err)
	d := metrics[0].Device()
	assert.Equal(t, "uuid:00000000-0000-0000-0000-000000000001", d.ID)
	assert.Equal(t, "Intel(R) Arc(TM) Pro B70 Graphics", d.Name)
	assert.Equal(t, perf.DeviceGPU, d.Kind)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     57,
		perf.MetricGPUMemTemp:  56,
		perf.MetricGPUPower:    140.31,
		perf.MetricGPUUtil:     22.22,
		perf.MetricGPUMemUsed:  23997.9140625 * mib,
		perf.MetricGPUMemTotal: 32656 * mib,
	}, byName(t, metrics))
}

func TestXpuSmi_ParseMultipleGPUsAnyColumnOrder(t *testing.T) {
	out := ` name , memory.total , index , utilization.gpu , memory.used , power.draw , uuid , temperature.gpu
Intel Arc Pro B70,32656,3,22.22,23997.9,140.31,00000000-0000-0000-0000-000000000003,57
Intel Arc A770,16384,9,N/A,1024,100.5,N/A,N/A
`
	metrics, err := ParseXpuSmiCSV(out, nil)
	require.NoError(t, err)
	devices := byDevice(metrics)
	require.Len(t, devices, 2)

	b70 := byName(t, devices["uuid:00000000-0000-0000-0000-000000000003"])
	assert.Equal(t, 22.22, b70[perf.MetricGPUUtil])
	assert.Equal(t, 57.0, b70[perf.MetricGPUTemp])

	// no uuid falls back to the index; N/A values are left out
	a770 := byName(t, devices["xpu-smi:9"])
	assert.Equal(t, map[string]float64{
		perf.MetricGPUPower:    100.5,
		perf.MetricGPUMemUsed:  1024 * mib,
		perf.MetricGPUMemTotal: 16384 * mib,
	}, a770)
}

func TestXpuSmi_ParseErrors(t *testing.T) {
	for _, out := range []string{
		"",
		"name,memory.used\nIntel GPU,1024\n",
		"index,name,memory.used\nnot-an-index,Intel GPU,1024\n",
	} {
		_, err := ParseXpuSmiCSV(out, nil)
		assert.Error(t, err, out)
	}
}

// xpuSmiDiscovery is shaped like `xpu-smi discovery -j` output (field names
// from the XPU Manager docs). The second GPU has no pci_bdf_address, so its
// address comes from drm_device, and the third has neither.
const xpuSmiDiscovery = `{
    "device_list": [
        {
            "device_function_type": "physical",
            "device_id": 0,
            "device_name": "Intel(R) Arc(TM) Pro B70 Graphics",
            "device_type": "GPU",
            "drm_device": "/dev/dri/card1",
            "pci_bdf_address": "0000:03:00.0",
            "pci_device_id": "0xe223",
            "uuid": "00000000-0000-0000-0000-000000000001",
            "vendor_id": "0x8086"
        },
        {
            "device_id": 1,
            "drm_device": "/dev/dri/card2",
            "uuid": "00000000-0000-0000-0000-000000000002"
        },
        {
            "device_id": 2,
            "uuid": "00000000-0000-0000-0000-000000000003"
        }
    ]
}`

func TestXpuSmi_ParseDiscovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sysfs paths contain colons, which Windows cannot create")
	}
	sysRoot := t.TempDir()
	dev := filepath.Join(sysRoot, "devices/pci0000:00/0000:00:01.0/0000:04:00.0")
	require.NoError(t, os.MkdirAll(dev, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(sysRoot, "class/drm/card2"), 0o755))
	if err := os.Symlink(dev, filepath.Join(sysRoot, "class/drm/card2/device")); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	pci, err := ParseXpuSmiDiscovery([]byte(xpuSmiDiscovery), sysRoot)
	require.NoError(t, err)
	assert.Equal(t, "0000:03:00.0", pci.lookup(0, ""))
	assert.Equal(t, "0000:04:00.0", pci.lookup(1, ""), "from drm_device")
	assert.Equal(t, "", pci.lookup(2, "00000000-0000-0000-0000-000000000003"))
	// matched by UUID when the index differs
	assert.Equal(t, "0000:03:00.0", pci.lookup(7, "00000000-0000-0000-0000-000000000001"))

	_, err = ParseXpuSmiDiscovery([]byte("not json"), sysRoot)
	assert.Error(t, err)
}

func TestXpuSmi_ParseUsesPCIAddress(t *testing.T) {
	out := `index,name,uuid,utilization.gpu
0,Intel Arc Pro B70,00000000-0000-0000-0000-000000000001,22
2,Intel Arc A770,00000000-0000-0000-0000-000000000003,5
`
	pci, err := ParseXpuSmiDiscovery([]byte(xpuSmiDiscovery), "")
	require.NoError(t, err)
	metrics, err := ParseXpuSmiCSV(out, pci)
	require.NoError(t, err)
	devices := byDevice(metrics)
	assert.Contains(t, devices, "pci:0000:03:00.0", "merges with sysfs, rocm-smi, ...")
	assert.Contains(t, devices, "uuid:00000000-0000-0000-0000-000000000003", "no PCI address")
}

// TestXpuSmi_Collect runs Collect against a fake xpu-smi that answers the
// query and discovery commands.
func TestXpuSmi_Collect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	writeFile := func(name, content string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(content), 0o755))
		return p
	}
	writeFile("discovery.json", xpuSmiDiscovery)
	writeFile("query.csv", "index,name,uuid,utilization.gpu\n0,Intel Arc Pro B70,00000000-0000-0000-0000-000000000001,22\n")
	bin := writeFile("xpu-smi", `#!/bin/sh
echo "$1" >> "`+calls+`"
case "$1" in
discovery) cat "`+dir+`/discovery.json" ;;
*) cat "`+dir+`/query.csv" ;;
esac
`)

	x := NewXpuSmi(config.XpuSmiSettings{Path: bin})
	for range 2 {
		metrics, err := x.Collect(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "pci:0000:03:00.0", metrics[0].Device().ID)
	}
	got, err := os.ReadFile(calls)
	require.NoError(t, err)
	// discovery runs once, since every GPU got a PCI address
	assert.Equal(t, 1, strings.Count(string(got), "discovery"))
}
