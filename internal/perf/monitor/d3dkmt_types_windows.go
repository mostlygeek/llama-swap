//go:build windows

package monitor

// Go copies of the D3DKMT structs and constants from the Windows SDK header
// d3dkmthk.h. Each comment names the SDK identifier so it can be looked up.
// The structs are passed to gdi32.dll by pointer, so field order and types
// must match the C layout; field names do not matter.

const maxEnumAdapters = 16

// d3dkmtEnumAdapters2 is D3DKMT_ENUMADAPTERS2.
type d3dkmtEnumAdapters2 struct {
	numAdapters uint32
	adapters    uintptr // *d3dkmtAdapterInfo
}

// d3dkmtAdapterInfo is D3DKMT_ADAPTERINFO.
type d3dkmtAdapterInfo struct {
	handle                      uint32
	adapterLUID                 kmtLUID
	numOfSources                uint32
	presentMoveRegionsPreferred int32
}

// d3dkmtOpenAdapterFromLUID is D3DKMT_OPENADAPTERFROMLUID.
type d3dkmtOpenAdapterFromLUID struct {
	adapterLUID kmtLUID
	handle      uint32
}

// d3dkmtCloseAdapter is D3DKMT_CLOSEADAPTER.
type d3dkmtCloseAdapter struct {
	handle uint32
}

// kmtQueryAdapterInfoType is KMTQUERYADAPTERINFOTYPE.
type kmtQueryAdapterInfoType int32

const (
	kmtqaiGetSegmentSize       kmtQueryAdapterInfoType = 3  // KMTQAITYPE_GETSEGMENTSIZE
	kmtqaiAdapterAddress       kmtQueryAdapterInfoType = 6  // KMTQAITYPE_ADAPTERADDRESS
	kmtqaiAdapterRegistryInfo  kmtQueryAdapterInfoType = 8  // KMTQAITYPE_ADAPTERREGISTRYINFO
	kmtqaiAdapterType          kmtQueryAdapterInfoType = 15 // KMTQAITYPE_ADAPTERTYPE
	kmtqaiAdapterPerfData      kmtQueryAdapterInfoType = 62 // KMTQAITYPE_ADAPTERPERFDATA
	kmtqaiAdapterPerfDataCaps  kmtQueryAdapterInfoType = 63 // KMTQAITYPE_ADAPTERPERFDATA_CAPS
	kmtqaiDriverDescription    kmtQueryAdapterInfoType = 65 // KMTQAITYPE_DRIVER_DESCRIPTION
	maxPath                                            = 260
	maxDriverDescriptionLength                         = 4096
)

// d3dkmtSegmentSizeInfo is D3DKMT_SEGMENTSIZEINFO.
type d3dkmtSegmentSizeInfo struct {
	dedicatedVideoMemorySize  uint64
	dedicatedSystemMemorySize uint64
	sharedSystemMemorySize    uint64
}

// d3dkmtAdapterRegistryInfo is D3DKMT_ADAPTERREGISTRYINFO.
type d3dkmtAdapterRegistryInfo struct {
	adapterString [maxPath]uint16
	biosString    [maxPath]uint16
	dacType       [maxPath]uint16
	chipType      [maxPath]uint16
}

// d3dkmtDriverDescription is D3DKMT_DRIVER_DESCRIPTION.
type d3dkmtDriverDescription struct {
	description [maxDriverDescriptionLength]uint16
}

// d3dkmtQueryAdapterInfo is D3DKMT_QUERYADAPTERINFO.
type d3dkmtQueryAdapterInfo struct {
	handle                uint32
	typ                   kmtQueryAdapterInfoType
	privateDriverData     uintptr
	privateDriverDataSize uint32
}

// d3dkmtAdapterPerfData is D3DKMT_ADAPTER_PERFDATA.
type d3dkmtAdapterPerfData struct {
	physicalAdapterIndex uint32
	memoryFrequency      uint64
	maxMemoryFrequency   uint64
	maxMemoryFrequencyOC uint64
	memoryBandwidth      uint64
	pcieBandwidth        uint64
	fanRPM               uint32
	power                uint32 // tenths of a percent of max power
	temperature          uint32 // deci-Celsius
	powerStateOverride   byte
}

// d3dkmtAdapterPerfDataCaps is D3DKMT_ADAPTER_PERFDATACAPS.
type d3dkmtAdapterPerfDataCaps struct {
	physicalAdapterIndex uint32
	maxMemoryBandwidth   uint64
	maxPCIEBandwidth     uint64
	maxFanRPM            uint32
	temperatureMax       uint32
	temperatureWarning   uint32
}

// d3dkmtAdapterAddress is D3DKMT_ADAPTERADDRESS.
type d3dkmtAdapterAddress struct {
	busNumber      uint32
	deviceNumber   uint32
	functionNumber uint32
}

// d3dkmtQueryStatisticsType is D3DKMT_QUERYSTATISTICS_TYPE.
type d3dkmtQueryStatisticsType int32

const (
	queryStatsAdapter d3dkmtQueryStatisticsType = 0 // D3DKMT_QUERYSTATISTICS_ADAPTER
	queryStatsSegment d3dkmtQueryStatisticsType = 3 // D3DKMT_QUERYSTATISTICS_SEGMENT
	queryStatsNode    d3dkmtQueryStatisticsType = 5 // D3DKMT_QUERYSTATISTICS_NODE
)
