//go:build windows

package monitor

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestD3dkmt_Capture writes this machine's D3DKMT readings, for every
// adapter including the ones the monitor skips, to the file named by
// $D3DKMT_CAPTURE. See testdata/README.md.
func TestD3dkmt_Capture(t *testing.T) {
	path := os.Getenv("D3DKMT_CAPTURE")
	if path == "" {
		t.Skip("set D3DKMT_CAPTURE to a file to capture a fixture")
	}
	require.NoError(t, initD3DKMT())
	infos, err := d3dkmEnumerateAdapters()
	require.NoError(t, err)

	var adapters []d3dkmtFixtureAdapter
	for _, ai := range infos {
		if ai.handle != 0 {
			d3dkmCloseAdapter(ai.handle)
		}
		h, err := d3dkmOpenAdapter(ai.adapterLUID)
		require.NoError(t, err)

		var r d3dkmtReading
		require.NoError(t, d3dkmQueryAdapterInfo(h, kmtqaiAdapterType, &r.AdapterType))
		r.Name = d3dkmGetAdapterName(h)
		r.PCI = d3dkmGetAdapterAddress(h)
		var sizes d3dkmtSegmentSizeInfo
		if d3dkmQueryAdapterInfo(h, kmtqaiGetSegmentSize, &sizes) == nil {
			r.SharedSystem = sizes.sharedSystemMemorySize
		}
		var caps d3dkmtAdapterPerfDataCaps
		if d3dkmQueryAdapterInfo(h, kmtqaiAdapterPerfDataCaps, &caps) == nil {
			r.MaxFanRPM = caps.maxFanRPM
		}
		var perfData d3dkmtAdapterPerfData
		if d3dkmQueryAdapterInfo(h, kmtqaiAdapterPerfData, &perfData) == nil {
			r.FanRPM, r.Power, r.Temperature = perfData.fanRPM, perfData.power, perfData.temperature
		}
		d3dkmCloseAdapter(h)

		nbSegments, _, err := d3dkmQueryAdapterStats(ai.adapterLUID)
		require.NoError(t, err)
		for seg := uint32(0); seg < nbSegments; seg++ {
			s, err := d3dkmQuerySegment(ai.adapterLUID, seg)
			require.NoError(t, err)
			r.Segments = append(r.Segments, s)
		}
		adapters = append(adapters, d3dkmtFixtureAdapter{
			LUID:          fmt.Sprintf("%08x%08x", uint32(ai.adapterLUID.highPart), ai.adapterLUID.lowPart),
			d3dkmtReading: r,
		})
	}
	b, err := json.MarshalIndent(adapters, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(b, '\n'), 0o644))
}
