package monitor

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// The D3DKMT reading and its interpretation, kept free of syscalls so it
// can be tested on every platform. The syscalls are in d3dkmt_windows.go.

// kmtLUID is LUID, the locally unique ID Windows gives each adapter.
type kmtLUID struct {
	lowPart  uint32
	highPart int32
}

// Bits of D3DKMT_ADAPTERTYPE.
const (
	adapterTypeRender      = 1 << 0  // RenderSupported
	adapterTypeSoftware    = 1 << 2  // SoftwareDevice
	adapterTypeComputeOnly = 1 << 11 // ComputeOnly
)

// segPropReservedDDR is PopulatedByReservedDDRByFirmware in the segment's
// SegmentProperties: the segment is system RAM set aside at boot, the
// carveout of an integrated GPU.
const segPropReservedDDR = 1 << 1

// d3dkmtSegment is one memory segment of an adapter, from
// D3DKMT_QUERYSTATISTICS_SEGMENT.
type d3dkmtSegment struct {
	Limit    uint64 `json:"limit"`    // CommitLimit
	Resident uint64 `json:"resident"` // BytesResident
	Aperture bool   `json:"aperture"` // system memory the GPU maps
	Props    uint64 `json:"props"`    // SegmentProperties
}

// d3dkmtReading is what one Collect reads for an adapter.
type d3dkmtReading struct {
	Name         string          `json:"name"`         // KMTQAITYPE_DRIVER_DESCRIPTION
	AdapterType  uint32          `json:"adapterType"`  // KMTQAITYPE_ADAPTERTYPE
	PCI          string          `json:"pci"`          // KMTQAITYPE_ADAPTERADDRESS
	SharedSystem uint64          `json:"sharedSystem"` // KMTQAITYPE_GETSEGMENTSIZE SharedSystemMemorySize
	Segments     []d3dkmtSegment `json:"segments"`
	MaxFanRPM    uint32          `json:"maxFanRPM"`   // KMTQAITYPE_ADAPTERPERFDATA_CAPS
	FanRPM       uint32          `json:"fanRPM"`      // KMTQAITYPE_ADAPTERPERFDATA
	Power        uint32          `json:"power"`       // tenths of a percent, not reported
	Temperature  uint32          `json:"temperature"` // deci-Celsius
}

// d3dkmtUsableAdapter reports whether an adapter is a GPU worth reporting.
// Windows also lists the Basic Render Driver (a software device) and
// indirect display adapters, such as virtual displays, which render on
// another GPU and report that GPU's statistics as their own.
func d3dkmtUsableAdapter(adapterType uint32) bool {
	if adapterType&adapterTypeSoftware != 0 {
		return false
	}
	return adapterType&(adapterTypeRender|adapterTypeComputeOnly) != 0
}

// d3dkmtIntegrated reports whether an adapter's memory is system RAM: it has
// no local segments, or its local segments are a carveout of system RAM.
func d3dkmtIntegrated(segs []d3dkmtSegment) bool {
	local := 0
	for _, s := range segs {
		if s.Aperture {
			continue
		}
		local++
		if s.Props&segPropReservedDDR != 0 {
			return true
		}
	}
	return local == 0
}

// d3dkmtMemory returns the adapter's used and total memory in bytes. A
// discrete GPU reports its VRAM: the local segments. An integrated GPU's
// carveout is small and it takes most of its memory from system RAM, so
// like amdgpu's VRAM plus GTT on Linux, it reports the carveout plus the
// system memory Windows lets it share (Task Manager's "Shared GPU memory").
//
// segs is empty when a segment could not be read: with one missing, a
// discrete GPU could look integrated, so no memory is reported then.
func d3dkmtMemory(segs []d3dkmtSegment, sharedSystem uint64) (used, total uint64, ok bool) {
	if len(segs) == 0 {
		return 0, 0, false
	}
	integrated := d3dkmtIntegrated(segs)
	for _, s := range segs {
		if !s.Aperture {
			used += s.Resident
			total += s.Limit
		} else if integrated {
			used += s.Resident
		}
	}
	if integrated {
		total += sharedSystem
	}
	return used, total, total > 0
}

// d3dkmtMetrics converts an adapter's reading to metrics. Drivers report 0
// for perf data they do not support, so zero values are left out. Power is
// a percentage of a maximum D3DKMT does not report, so it is left out.
func d3dkmtMetrics(dev perf.Device, r d3dkmtReading, util float64, utilOK bool) []perf.Metric {
	g := newGPUMetrics(dev)
	if used, total, ok := d3dkmtMemory(r.Segments, r.SharedSystem); ok {
		g.add(perf.MetricGPUMemUsed, float64(used), true, perf.UnitBytes)
		g.add(perf.MetricGPUMemTotal, float64(total), true, perf.UnitBytes)
	}
	g.add(perf.MetricGPUUtil, util, utilOK, perf.UnitPercent)
	g.add(perf.MetricGPUTemp, float64(r.Temperature)/10, r.Temperature > 0, perf.UnitCelsius)
	g.add(perf.MetricGPUFan, d3dkmtFanPct(r.FanRPM, r.MaxFanRPM), r.MaxFanRPM > 0, perf.UnitPercent)
	return g.out
}

// d3dkmtDevice returns the device for the index-th reported adapter.
func d3dkmtDevice(index int, luid kmtLUID, r d3dkmtReading) perf.Device {
	id := perf.GPUDeviceID(config.MonitorD3dkmt, r.PCI, "", 0)
	if r.PCI == "" {
		id = fmt.Sprintf("%s:%08x%08x", config.MonitorD3dkmt, uint32(luid.highPart), luid.lowPart) // #nosec G115 -- driver-reported adapter ids fit int32 by construction
	}
	name := strings.TrimSpace(r.Name)
	if name == "" {
		name = fmt.Sprintf("GPU %d", index)
	}
	return perf.Device{Kind: perf.DeviceGPU, ID: id, Index: index, Name: name}
}

// d3dkmtNodeUtil returns a node's busy percentage from the change in its
// running time (100ns units) over elapsed100ns, or -1 when the counter went
// backwards or no time passed.
func d3dkmtNodeUtil(prev, cur uint64, elapsed100ns int64) float64 {
	if cur < prev || elapsed100ns <= 0 {
		return -1
	}
	return min(100, float64(cur-prev)/float64(elapsed100ns)*100)
}

// d3dkmtFanPct returns fan speed as a percentage of maxFanRPM, clamped to
// 100%.
func d3dkmtFanPct(fanRPM, maxFanRPM uint32) float64 {
	if maxFanRPM == 0 {
		return 0
	}
	return min(100, float64(fanRPM)/float64(maxFanRPM)*100)
}

// pdhSample is one instance of the \GPU Engine(*)\Utilization Percentage
// counter, e.g. "pid_1234_luid_0x00000000_0x000148BF_phys_0_eng_2_engtype_3D".
type pdhSample struct {
	instance string
	value    float64
}

// pdhAdapterUtil returns each adapter's utilization the way Task Manager
// shows it: each engine's use summed over processes, then the busiest
// engine. Summing across engines would count a GPU copying and computing at
// the same time twice.
func pdhAdapterUtil(samples []pdhSample) map[kmtLUID]float64 {
	type engineKey struct {
		luid   kmtLUID
		engine string
	}
	perEngine := make(map[engineKey]float64)
	for _, s := range samples {
		luid, engine, ok := parsePdhInstance(s.instance)
		if !ok {
			continue
		}
		perEngine[engineKey{luid, engine}] += s.value
	}
	out := make(map[kmtLUID]float64)
	for k, v := range perEngine {
		out[k.luid] = max(out[k.luid], min(v, 100))
	}
	return out
}

// parsePdhInstance splits a GPU Engine instance name into the adapter LUID
// and the engine, "phys_<n>_eng_<n>".
func parsePdhInstance(name string) (kmtLUID, string, bool) {
	luid, ok := parsePdhLuid(name)
	if !ok {
		return kmtLUID{}, "", false
	}
	i := strings.Index(name, "_phys_")
	if i < 0 {
		return kmtLUID{}, "", false
	}
	engine := name[i+1:]
	if j := strings.Index(engine, "_engtype"); j >= 0 {
		engine = engine[:j]
	}
	return luid, engine, true
}

// parsePdhLuid extracts the adapter LUID (high and low parts) from a PDH
// GPU Engine instance name.
func parsePdhLuid(name string) (kmtLUID, bool) {
	idx := strings.Index(name, "luid_0x")
	if idx < 0 {
		return kmtLUID{}, false
	}
	parts := strings.SplitN(name[idx+7:], "_", 3)
	if len(parts) < 3 {
		return kmtLUID{}, false
	}
	hp, err := strconv.ParseUint(parts[0], 16, 32)
	if err != nil {
		return kmtLUID{}, false
	}
	lp, err := strconv.ParseUint(strings.TrimPrefix(parts[1], "0x"), 16, 32)
	if err != nil {
		return kmtLUID{}, false
	}
	return kmtLUID{lowPart: uint32(lp), highPart: int32(hp)}, true // #nosec G115 -- driver-reported counters are non-negative by construction
}
