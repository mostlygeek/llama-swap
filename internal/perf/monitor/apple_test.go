package monitor

import (
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ioregSample = `+-o AGXAcceleratorG13X  <class AGXAcceleratorG13X, id 0x1000009a1, registered, matched, active, busy 0 (39191 ms), retain 108>
    {
      "model" = "Apple M1 Pro"
      "gpu-core-count" = 16
      "PerformanceStatistics" = {"In use system memory (driver)"=0,"Alloc system memory"=14511046656,"Tiler Utilization %"=34,"recoveryCount"=0,"Renderer Utilization %"=34,"Device Utilization %"=34,"In use system memory"=7688503296}
      "IOClass" = "AGXAcceleratorG13X"
    }`

func TestIoreg_ParseOutput(t *testing.T) {
	const total = 32 * 1024 * mib
	metrics := ParseIoregOutput([]byte(ioregSample), total)
	require.NotEmpty(t, metrics)

	d := metrics[0].Device()
	assert.Equal(t, appleGPUID, d.ID)
	assert.Equal(t, "Apple M1 Pro (16-core GPU)", d.Name)
	// no temperature, power or fan: ioreg does not expose them
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:     34,
		perf.MetricGPUMemUsed:  7688503296,
		perf.MetricGPUMemTotal: total,
	}, byName(t, metrics))
}

func TestIoreg_ParseOutputNoGPU(t *testing.T) {
	assert.Nil(t, ParseIoregOutput([]byte("no gpu here"), 1))
}

func TestIoreg_ParseOutputMissingModelAndTotal(t *testing.T) {
	metrics := ParseIoregOutput([]byte(`"Device Utilization %"=50,"In use system memory"=1048576`), 0)
	require.NotEmpty(t, metrics)
	assert.Equal(t, "Apple GPU", metrics[0].Device().Name)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:    50,
		perf.MetricGPUMemUsed: 1048576,
	}, byName(t, metrics))
}

func TestMactop_ParseLine(t *testing.T) {
	line := `{"soc_metrics":{"gpu_power":12.5,"gpu_freq_mhz":1398,"gpu_temp":48.2},"memory":{"total":34359738368,"used":20000000000},"gpu_usage":61.5,"system_info":{"name":"Apple M2 Max","gpu_core_count":38},"fans":[{"rpm":2000,"min_rpm":1000,"max_rpm":5000},{"rpm":3000,"min_rpm":1000,"max_rpm":5000}],"temperatures":[{"group":"CPU","avg_celsius":55},{"group":"Memory","avg_celsius":44.5}]}`

	metrics := ParseMactopLine(line)
	require.NotEmpty(t, metrics)
	d := metrics[0].Device()
	assert.Equal(t, appleGPUID, d.ID)
	assert.Equal(t, "Apple M2 Max (38-core GPU)", d.Name)
	// whole-system memory is not reported as GPU memory
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:    61.5,
		perf.MetricGPUPower:   12.5,
		perf.MetricGPUTemp:    48.2,
		perf.MetricGPUMemTemp: 44.5,
		perf.MetricGPUFan:     50, // 2000 and 3000 of 5000 RPM
	}, byName(t, metrics))
}

func TestMactop_ParseLineMissingSensors(t *testing.T) {
	metrics := ParseMactopLine(`{"gpu_usage":5,"soc_metrics":{"gpu_power":1}}`)
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:  5,
		perf.MetricGPUPower: 1,
	}, byName(t, metrics))
	assert.Equal(t, "Apple GPU", metrics[0].Device().Name)

	// a missing value is left out, a reported 0 is kept
	metrics = ParseMactopLine(`{"gpu_usage":0}`)
	assert.Equal(t, map[string]float64{perf.MetricGPUUtil: 0}, byName(t, metrics))
}

func TestMactop_ParseLineInvalid(t *testing.T) {
	assert.Nil(t, ParseMactopLine(""))
	assert.Nil(t, ParseMactopLine("not json"))
}

func TestIoreg_M1Pro(t *testing.T) {
	const total = 32 * 1024 * mib
	metrics := ParseIoregOutput([]byte(readFixture(t, "ioreg/m1-pro.txt")), total)
	require.NotEmpty(t, metrics)
	d := metrics[0].Device()
	assert.Equal(t, appleGPUID, d.ID)
	assert.Equal(t, "Apple M1 Pro (16-core GPU)", d.Name)
	// "In use system memory", not "Alloc system memory" or the driver's share
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:     7,
		perf.MetricGPUMemUsed:  596557824,
		perf.MetricGPUMemTotal: total,
	}, byName(t, metrics))
}

func TestMactop_M1Pro(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(readFixture(t, "mactop/m1-pro.jsonl")), "\n")
	require.Len(t, lines, 2)
	for _, line := range lines {
		require.NotNil(t, ParseMactopLine(line))
	}

	metrics := ParseMactopLine(lines[0])
	d := metrics[0].Device()
	assert.Equal(t, appleGPUID, d.ID)
	assert.Equal(t, "Apple M1 Pro (16-core GPU)", d.Name)
	// the fans are stopped: 0 rpm is below min_rpm, so 0%
	assert.Equal(t, map[string]float64{
		perf.MetricGPUUtil:    20.65154420582459,
		perf.MetricGPUPower:   0.07884019,
		perf.MetricGPUTemp:    39.09983,
		perf.MetricGPUMemTemp: 34.1,
		perf.MetricGPUFan:     0,
	}, byName(t, metrics))
}
