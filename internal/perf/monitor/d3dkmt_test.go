package monitor

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gib = 1024 * mib

// d3dkmtFixtureAdapter is one adapter in a testdata/d3dkmt fixture.
type d3dkmtFixtureAdapter struct {
	LUID string `json:"luid"`
	d3dkmtReading
}

// collectD3dkmtFixture runs a fixture through the monitor's filtering and
// conversion, with the given utilization per LUID.
func collectD3dkmtFixture(t *testing.T, path string, util map[string]float64) []perf.Metric {
	t.Helper()
	var adapters []d3dkmtFixtureAdapter
	require.NoError(t, json.Unmarshal([]byte(readFixture(t, path)), &adapters))

	var out []perf.Metric
	index := 0
	for _, a := range adapters {
		if !d3dkmtUsableAdapter(a.AdapterType) {
			continue
		}
		v, err := strconv.ParseUint(a.LUID, 16, 64)
		require.NoError(t, err)
		luid := kmtLUID{lowPart: uint32(v), highPart: int32(v >> 32)}
		u, ok := util[a.LUID]
		out = append(out, d3dkmtMetrics(d3dkmtDevice(index, luid, a.d3dkmtReading), a.d3dkmtReading, u, ok)...)
		index++
	}
	return out
}

func TestD3dkmt_Rtx3070tiRadeon680m(t *testing.T) {
	metrics := collectD3dkmtFixture(t, "d3dkmt/rtx3070ti-680m.json", map[string]float64{
		"0000000000010fd9": 0,
		"000000000000f591": 3,
	})
	devices := byDevice(metrics)

	// The virtual display, an indirect display adapter that reports the
	// iGPU's statistics as its own, and the Basic Render Driver are skipped.
	require.Len(t, devices, 2)

	nvidia := devices["pci:0000:01:00.0"]
	require.NotEmpty(t, nvidia)
	assert.Equal(t, perf.Device{Kind: perf.DeviceGPU, ID: "pci:0000:01:00.0", Index: 0, Name: "NVIDIA GeForce RTX 3070 Ti Laptop GPU"}, nvidia[0].Device())
	// VRAM only, not the apertures into shared system memory
	assert.Equal(t, map[string]float64{
		perf.MetricGPUMemUsed:  462848,
		perf.MetricGPUMemTotal: 8407482368,
		perf.MetricGPUUtil:     0,
		perf.MetricGPUTemp:     61.9,
	}, byName(t, nvidia))

	amd := devices["pci:0000:34:00.0"]
	require.NotEmpty(t, amd)
	assert.Equal(t, perf.Device{Kind: perf.DeviceGPU, ID: "pci:0000:34:00.0", Index: 1, Name: "AMD Radeon(TM) Graphics"}, amd[0].Device())
	// the carveout plus shared system memory
	assert.Equal(t, map[string]float64{
		perf.MetricGPUMemUsed:  200921088 + 211836928 + 261230592 + 365473792,
		perf.MetricGPUMemTotal: 251080704 + 255844352 + 8156196864,
		perf.MetricGPUUtil:     3,
		perf.MetricGPUTemp:     65,
	}, byName(t, amd))
}

func TestD3dkmt_UsableAdapter(t *testing.T) {
	assert.True(t, d3dkmtUsableAdapter(0x2313), "hybrid discrete GPU")
	assert.True(t, d3dkmtUsableAdapter(0x232b), "hybrid integrated GPU")
	assert.True(t, d3dkmtUsableAdapter(adapterTypeComputeOnly), "compute only")
	assert.False(t, d3dkmtUsableAdapter(0x342), "indirect display, no render")
	assert.False(t, d3dkmtUsableAdapter(0x105), "Basic Render Driver")
}

func TestD3dkmt_Memory(t *testing.T) {
	vram := d3dkmtSegment{Limit: 8 * gib, Resident: 1 * gib, Props: 0x104}
	carveout := d3dkmtSegment{Limit: 512 * mib, Resident: 100 * mib, Props: 0x106}
	aperture := d3dkmtSegment{Limit: 16 * gib, Resident: 2 * gib, Aperture: true, Props: 0x101}

	used, total, ok := d3dkmtMemory([]d3dkmtSegment{aperture, vram}, 8*gib)
	assert.True(t, ok)
	assert.Equal(t, uint64(1*gib), used, "discrete: VRAM only")
	assert.Equal(t, uint64(8*gib), total)

	used, total, ok = d3dkmtMemory([]d3dkmtSegment{carveout, aperture}, 8*gib)
	assert.True(t, ok)
	assert.Equal(t, uint64(100*mib+2*gib), used, "integrated: carveout plus shared")
	assert.Equal(t, uint64(512*mib+8*gib), total)

	used, total, ok = d3dkmtMemory([]d3dkmtSegment{aperture}, 8*gib)
	assert.True(t, ok)
	assert.Equal(t, uint64(2*gib), used, "integrated without carveout")
	assert.Equal(t, uint64(8*gib), total)

	_, _, ok = d3dkmtMemory([]d3dkmtSegment{aperture}, 0)
	assert.False(t, ok, "no total known")
	_, _, ok = d3dkmtMemory(nil, 0)
	assert.False(t, ok, "no segments")
}

func TestD3dkmt_DeviceFallbacks(t *testing.T) {
	luid := kmtLUID{lowPart: 0x148bf, highPart: 1}
	dev := d3dkmtDevice(2, luid, d3dkmtReading{Name: "  "})
	assert.Equal(t, "d3dkmt:00000001000148bf", dev.ID)
	assert.Equal(t, "GPU 2", dev.Name)
}

func TestD3dkmt_ZeroPerfDataLeftOut(t *testing.T) {
	dev := perf.Device{ID: "pci:0000:01:00.0"}
	got := d3dkmtMetrics(dev, d3dkmtReading{}, 0, false)
	assert.Empty(t, got, "drivers report 0 for values they don't support")
}

func TestD3dkmt_NodeUtil(t *testing.T) {
	assert.Equal(t, 50.0, d3dkmtNodeUtil(1000, 51000, 100000))
	assert.Equal(t, 100.0, d3dkmtNodeUtil(0, 200000, 100000), "clamped")
	assert.Equal(t, 0.0, d3dkmtNodeUtil(1000, 1000, 100000))
	assert.Equal(t, -1.0, d3dkmtNodeUtil(9000, 1000, 100000), "counter went backwards")
	assert.Equal(t, -1.0, d3dkmtNodeUtil(1000, 2000, 0), "no time passed")
}

func TestD3dkmt_FanPct(t *testing.T) {
	assert.Equal(t, 50.0, d3dkmtFanPct(1500, 3000))
	assert.Equal(t, 100.0, d3dkmtFanPct(4000, 3000))
	assert.Equal(t, 0.0, d3dkmtFanPct(1500, 0))
}

func TestD3dkmt_PdhAdapterUtil(t *testing.T) {
	got := pdhAdapterUtil([]pdhSample{
		// two processes on the 3D engine add up
		{"pid_100_luid_0x00000000_0x0000F591_phys_0_eng_0_engtype_3D", 30},
		{"pid_200_luid_0x00000000_0x0000F591_phys_0_eng_0_engtype_3D", 25},
		// a busy copy engine at the same time does not add to it
		{"pid_100_luid_0x00000000_0x0000F591_phys_0_eng_5_engtype_Copy", 40},
		// an engine is capped at 100
		{"pid_300_luid_0x00000000_0x00010FD9_phys_0_eng_8_engtype_Compute_1", 80},
		{"pid_400_luid_0x00000000_0x00010FD9_phys_0_eng_8_engtype_Compute_1", 70},
		{"not_an_engine", 99},
	})
	assert.Equal(t, map[kmtLUID]float64{
		{lowPart: 0xf591}:  55,
		{lowPart: 0x10fd9}: 100,
	}, got)
}

func TestD3dkmt_ParsePdhInstance(t *testing.T) {
	luid, engine, ok := parsePdhInstance("pid_1388_luid_0x00000001_0x00011372_phys_0_eng_8_engtype_Compute_1")
	assert.True(t, ok)
	assert.Equal(t, kmtLUID{lowPart: 0x11372, highPart: 1}, luid)
	assert.Equal(t, "phys_0_eng_8", engine)

	for _, bad := range []string{
		"",
		"invalid_string_without_luid",
		"pid_1234_luid_0xZZZZ_0xGGGG_phys_0",
		"pid_1234_luid_0x00000000",
		"pid_1_luid_0x00000000_0x00000001_eng_0",
	} {
		_, _, ok := parsePdhInstance(bad)
		assert.False(t, ok, bad)
	}
}
