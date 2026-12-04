package monitor

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRocmSmi_ParseV5(t *testing.T) {
	// rocm-smi 5.7.0-1 (Ubuntu 24)
	out := `device,GPU ID,Temperature (Sensor edge) (C),Temperature (Sensor junction) (C),Temperature (Sensor memory) (C),Fan speed (level),Fan speed (%),Fan RPM,Average Graphics Package Power (W),GPU use (%),GPU memory use (%),Memory Activity,VRAM Total Memory (B),VRAM Total Used Memory (B),Card series,Card model,Card vendor,Card SKU
card0,0x7551,38.0,38.0,39.0,51,20,1068,15.0,3,0,N/A,34359738368,17179869184,0x1002,0x1002,0x1002,APM123456
`
	metrics := ParseRocmSmiCSV(out)
	require.NotEmpty(t, metrics)
	d := metrics[0].Device()
	assert.Equal(t, "rocm-smi:0", d.ID)
	assert.Equal(t, "card0", d.Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     38,
		perf.MetricGPUMemTemp:  39,
		perf.MetricGPUFan:      20,
		perf.MetricGPUPower:    15,
		perf.MetricGPUUtil:     3,
		perf.MetricGPUMemUsed:  17179869184,
		perf.MetricGPUMemTotal: 34359738368,
	}, byName(t, metrics))
}

func TestRocmSmi_ParseV7WithBus(t *testing.T) {
	// rocm-smi 7.1.1-0ubuntu1 (Ubuntu 26) with --showbus
	out := `device,Device Name,Device ID,Device Rev,Subsystem ID,GUID,PCI Bus,Temperature (Sensor edge) (C),Temperature (Sensor junction) (C),Temperature (Sensor memory) (C),Fan speed (level),Fan speed (%),Fan RPM,Average Graphics Package Power (W),GPU use (%),GPU Memory Allocated (VRAM%),GPU Memory Read/Write Activity (%),Memory Activity,Avg. Memory Bandwidth,VRAM Total Memory (B),VRAM Total Used Memory (B),Card Series,Card Model,Card Vendor,Card SKU,Node ID,GFX Version
card0,N/A,0x7551,0xc0,0x1234,55555,0000:03:00.0,38.0,38.0,39.0,51,20,1068,15.0,3,88,0,N/A,0,34359738368,17179869184,Radeon AI PRO R9700,0x7551,0x1002,APM123456,1,gfx1201
`
	metrics := ParseRocmSmiCSV(out)
	require.NotEmpty(t, metrics)
	d := metrics[0].Device()
	assert.Equal(t, "pci:0000:03:00.0", d.ID)
	assert.Equal(t, "Radeon AI PRO R9700 card0 (gfx1201)", d.Name)
	assert.Equal(t, 15.0, byName(t, metrics)[perf.MetricGPUPower])
}

func TestRocmSmi_CurrentPowerNotAvailable(t *testing.T) {
	// #1154: current socket power is N/A, use the average instead of 0
	out := `device,Current Socket Graphics Package Power (W),Average Graphics Package Power (W),Fan speed (%)
card0,N/A,42.0,N/A
card1,100.0,90.0,N/A
`
	devices := byDevice(ParseRocmSmiCSV(out))
	require.Len(t, devices, 2)
	card0 := byName(t, devices["rocm-smi:0"])
	assert.Equal(t, map[string]float64{perf.MetricGPUPower: 42}, card0)
	assert.Equal(t, 100.0, byName(t, devices["rocm-smi:1"])[perf.MetricGPUPower])
}

func TestRocmSmi_SeparateTablesAreCombined(t *testing.T) {
	out := `device,GPU use (%)
card0,10
card1,20

device,PCI Bus
card0,0000:03:00.0
card1,0000:04:00.0

device,Max Graphics Package Power (W)
card0,225.0
card1,N/A
`
	devices := byDevice(ParseRocmSmiCSV(out))
	require.Len(t, devices, 2)
	assert.Equal(t, map[string]float64{perf.MetricGPUUtil: 10, perf.MetricGPUPowerLimit: 225}, byName(t, devices["pci:0000:03:00.0"]))
	assert.Equal(t, map[string]float64{perf.MetricGPUUtil: 20}, byName(t, devices["pci:0000:04:00.0"]))
}

func TestRocmSmi_InvalidLines(t *testing.T) {
	assert.Empty(t, ParseRocmSmiCSV(""))
	assert.Empty(t, ParseRocmSmiCSV("card0,0x7551,38.0\n"))              // no header
	assert.Empty(t, ParseRocmSmiCSV("device,GPU use (%)\ncard0,1,2\n"))  // field count mismatch
	assert.Empty(t, ParseRocmSmiCSV("device,GPU use (%)\nnotacard,1\n")) // bad device
}

func TestRocmSmi_StrixHaloR9700(t *testing.T) {
	// rocm-smi lib 7.8.0: current power is N/A on the R9700 but set on the
	// APU, and the APU's PCI bus is upper case
	devices := byDevice(ParseRocmSmiCSV(readFixture(t, "rocm-smi/strix-halo-r9700.csv")))
	require.Len(t, devices, 2)

	r9700 := devices["pci:0000:05:00.0"]
	require.NotEmpty(t, r9700)
	assert.Equal(t, "AMD Radeon AI PRO R9700 card0 (gfx1201)", r9700[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     22,
		perf.MetricGPUMemTemp:  20,
		perf.MetricGPUFan:      30,
		perf.MetricGPUPower:    13,
		perf.MetricGPUUtil:     3,
		perf.MetricGPUMemUsed:  59949056,
		perf.MetricGPUMemTotal: 34208743424,
	}, byName(t, r9700))

	apu := devices["pci:0000:c2:00.0"]
	require.NotEmpty(t, apu)
	assert.Equal(t, "Radeon 8060S Graphics card1 (gfx1151)", apu[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUTemp:     37,
		perf.MetricGPUPower:    7.066,
		perf.MetricGPUUtil:     0,
		perf.MetricGPUMemUsed:  163246080,
		perf.MetricGPUMemTotal: 536870912, // the carveout only
	}, byName(t, apu))
}
