package perf

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPerf_NormalizePCIAddress(t *testing.T) {
	tests := map[string]string{
		"00000000:03:00.0":                 "0000:03:00.0", // nvidia-smi
		"0000:03:00.0":                     "0000:03:00.0", // sysfs, rocm-smi
		"0000:0A:00.0":                     "0000:0a:00.0",
		"03:00.0":                          "0000:03:00.0",
		"1002:744C-1EAE:7905-0000:03:00.0": "0000:03:00.0", // LACT
		"0001:c1:00.1":                     "0001:c1:00.1",
		"":                                 "",
		"N/A":                              "",
		"GPU-1234":                         "",
		"100000000:03:00.0":                "", // domain too large
	}
	for in, want := range tests {
		assert.Equal(t, want, NormalizePCIAddress(in), in)
	}
}

func TestPerf_GPUDeviceID(t *testing.T) {
	assert.Equal(t, "pci:0000:03:00.0", GPUDeviceID("nvidia-smi", "00000000:03:00.0", "GPU-1", 0))
	assert.Equal(t, "uuid:GPU-1", GPUDeviceID("nvidia-smi", "N/A", "GPU-1", 0))
	assert.Equal(t, "nvidia-smi:2", GPUDeviceID("nvidia-smi", "", "[N/A]", 2))
}

func TestPerf_ParseFloat(t *testing.T) {
	for _, s := range []string{"", "N/A", "[N/A]", "[Not Supported]", "abc"} {
		_, ok := ParseFloat(s)
		assert.False(t, ok, s)
	}
	v, ok := ParseFloat(" 56.90 ")
	assert.True(t, ok)
	assert.Equal(t, 56.9, v)
	v, ok = ParseFloat("0")
	assert.True(t, ok)
	assert.Equal(t, 0.0, v)
}
