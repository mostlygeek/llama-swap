//go:build windows

package monitor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
	"unsafe"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"golang.org/x/sys/windows"
)

var (
	d3dkmDLL                *windows.LazyDLL
	procEnumAdapters2       *windows.LazyProc
	procOpenAdapterFromLuid *windows.LazyProc
	procCloseAdapter        *windows.LazyProc
	procQueryAdapterInfo    *windows.LazyProc
	procQueryStatistics     *windows.LazyProc
	d3dkmtInitOnce          sync.Once
	d3dkmtInitErr           error
)

// initD3DKMT lazily loads gdi32.dll and resolves D3DKMT function pointers.
// Safe for concurrent use via sync.Once.
func initD3DKMT() error {
	d3dkmtInitOnce.Do(func() {
		d3dkmDLL = windows.NewLazySystemDLL("gdi32.dll")

		procEnumAdapters2 = d3dkmDLL.NewProc("D3DKMTEnumAdapters2")
		procOpenAdapterFromLuid = d3dkmDLL.NewProc("D3DKMTOpenAdapterFromLuid")
		procCloseAdapter = d3dkmDLL.NewProc("D3DKMTCloseAdapter")
		procQueryAdapterInfo = d3dkmDLL.NewProc("D3DKMTQueryAdapterInfo")
		procQueryStatistics = d3dkmDLL.NewProc("D3DKMTQueryStatistics")

		for name, p := range map[string]*windows.LazyProc{
			"D3DKMTEnumAdapters2":       procEnumAdapters2,
			"D3DKMTOpenAdapterFromLuid": procOpenAdapterFromLuid,
			"D3DKMTCloseAdapter":        procCloseAdapter,
			"D3DKMTQueryAdapterInfo":    procQueryAdapterInfo,
			"D3DKMTQueryStatistics":     procQueryStatistics,
		} {
			if err := p.Find(); err != nil {
				d3dkmtInitErr = fmt.Errorf("D3DKMT %s not found: %w", name, err)
				return
			}
		}
	})
	return d3dkmtInitErr
}

// ntstatusCall invokes a D3DKMT function and returns a non-nil error if the
// NTSTATUS result is not STATUS_SUCCESS (0).
func ntstatusCall(proc *windows.LazyProc, arg unsafe.Pointer) error {
	ret, _, _ := proc.Call(uintptr(arg))
	if ret != 0 {
		return fmt.Errorf("NTSTATUS 0x%08x", uint32(ret)) // #nosec G115 -- NTSTATUS is a 32-bit code; truncating the syscall uintptr to uint32 is exact
	}
	return nil
}

// d3dkmEnumerateAdapters enumerates all available graphics adapters via
// D3DKMTEnumAdapters2.
func d3dkmEnumerateAdapters() ([]d3dkmtAdapterInfo, error) {
	var adapters [maxEnumAdapters]d3dkmtAdapterInfo
	enum := d3dkmtEnumAdapters2{
		numAdapters: maxEnumAdapters,
		adapters:    uintptr(unsafe.Pointer(&adapters[0])), // #nosec G103 -- fixed-layout struct marshalled across the Win32 syscall boundary, used synchronously
	}
	if err := ntstatusCall(procEnumAdapters2, unsafe.Pointer(&enum)); err != nil { // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		return nil, fmt.Errorf("EnumAdapters2: %w", err)
	}
	if enum.numAdapters == 0 {
		return nil, fmt.Errorf("no adapters found")
	}
	result := make([]d3dkmtAdapterInfo, enum.numAdapters)
	copy(result, adapters[:enum.numAdapters])
	return result, nil
}

// d3dkmOpenAdapter opens a D3DKMT adapter handle for the given LUID.
func d3dkmOpenAdapter(luid kmtLUID) (uint32, error) {
	req := d3dkmtOpenAdapterFromLUID{
		adapterLUID: luid,
	}
	if err := ntstatusCall(procOpenAdapterFromLuid, unsafe.Pointer(&req)); err != nil { // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		return 0, fmt.Errorf("OpenAdapterFromLuid: %w", err)
	}
	return req.handle, nil
}

// d3dkmCloseAdapter closes a previously opened D3DKMT adapter handle.
func d3dkmCloseAdapter(hAdapter uint32) error {
	req := d3dkmtCloseAdapter{handle: hAdapter}
	return ntstatusCall(procCloseAdapter, unsafe.Pointer(&req)) // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
}

// d3dkmQueryAdapterInfo fills *data with the adapter info of type typ.
func d3dkmQueryAdapterInfo[T any](hAdapter uint32, typ kmtQueryAdapterInfoType, data *T) error {
	req := d3dkmtQueryAdapterInfo{
		handle:                hAdapter,
		typ:                   typ,
		privateDriverData:     uintptr(unsafe.Pointer(data)), // #nosec G103 -- fixed-layout struct marshalled across the Win32 syscall boundary, used synchronously
		privateDriverDataSize: uint32(unsafe.Sizeof(*data)),  // #nosec G115 -- sizeof a small fixed struct (<= 808 bytes), cannot overflow uint32
	}
	if err := ntstatusCall(procQueryAdapterInfo, unsafe.Pointer(&req)); err != nil { // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		return fmt.Errorf("QueryAdapterInfo(%d): %w", typ, err)
	}
	return nil
}

// d3dkmGetAdapterAddress returns the adapter's PCI address, e.g.
// "0000:01:00.0", or "" if it has none (software and virtual adapters).
// D3DKMT does not report the PCI domain, so it is always 0000.
func d3dkmGetAdapterAddress(hAdapter uint32) string {
	var addr d3dkmtAdapterAddress
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiAdapterAddress, &addr); err != nil {
		return ""
	}
	if addr.busNumber > 0xff || addr.deviceNumber > 0x1f || addr.functionNumber > 7 {
		return ""
	}
	return fmt.Sprintf("0000:%02x:%02x.%x", addr.busNumber, addr.deviceNumber, addr.functionNumber)
}

// d3dkmGetAdapterName returns the adapter's product name, e.g. "NVIDIA
// GeForce RTX 3070 Ti Laptop GPU", or "" if the driver reports none.
func d3dkmGetAdapterName(hAdapter uint32) string {
	// DRIVER_DESCRIPTION needs Windows 10 1809 or later
	var desc d3dkmtDriverDescription
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiDriverDescription, &desc); err == nil {
		if s := windows.UTF16ToString(desc.description[:]); s != "" {
			return s
		}
	}
	var reg d3dkmtAdapterRegistryInfo
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiAdapterRegistryInfo, &reg); err == nil {
		return windows.UTF16ToString(reg.adapterString[:])
	}
	return ""
}

// queryStatsBuffer is D3DKMT_QUERYSTATISTICS on x64 (808 bytes).
type queryStatsBuffer struct {
	typ         int32   // offset 0: Type
	adapterLUID kmtLUID // offset 4: AdapterLuid
	process     uintptr // offset 16: hProcess
	// offset 24: QueryResult. A union of structs holding ULONGLONGs, so its
	// size is a multiple of 8.
	_result [776]byte
	// offset 800: the input union, QuerySegment.SegmentId or
	// QueryNode.NodeId. Putting it anywhere else makes every query read
	// segment or node 0.
	queryID int32
	_       int32
}

func init() {
	var buf queryStatsBuffer
	if unsafe.Sizeof(buf) != 808 {
		panic(fmt.Sprintf("queryStatsBuffer size %d != expected 808 (sizeof D3DKMT_QUERYSTATISTICS on x64)", unsafe.Sizeof(buf)))
	}
	if unsafe.Offsetof(buf.queryID) != 800 {
		panic(fmt.Sprintf("queryStatsBuffer.queryID offset %d != expected 800", unsafe.Offsetof(buf.queryID)))
	}

	var perfData d3dkmtAdapterPerfData
	if unsafe.Sizeof(perfData) != 64 {
		panic(fmt.Sprintf("D3DKMT_ADAPTER_PERFDATA size %d != expected 64 on x64", unsafe.Sizeof(perfData)))
	}

	var caps d3dkmtAdapterPerfDataCaps
	if unsafe.Sizeof(caps) != 40 {
		panic(fmt.Sprintf("D3DKMT_ADAPTER_PERFDATACAPS size %d != expected 40 on x64", unsafe.Sizeof(caps)))
	}
}

// Offsets in QueryResult.
const (
	// D3DKMT_QUERYSTATISTICS_ADAPTER_INFORMATION
	qsoffsetNbSegments = 0
	qsoffsetNodeCount  = 4
	// D3DKMT_QUERYSTATSTICS_SEGMENT_INFORMATION
	qsoffsetCommitLimit   = 0
	qsoffsetBytesResident = 16
	qsoffsetAperture      = 40
	qsoffsetSegmentProps  = 104
	// D3DKMT_QUERYSTATISTICS_NODE_INFORMATION: GlobalInformation.RunningTime
	qsoffsetRunningTime = 0
)

func d3dkmQueryStatistics(typ d3dkmtQueryStatisticsType, luid kmtLUID, id uint32) (*queryStatsBuffer, error) {
	buf := &queryStatsBuffer{typ: int32(typ), adapterLUID: luid, queryID: int32(id)} // #nosec G115 -- D3DKMT_QUERYSTATISTICS Type and NodeId are INT32 fields in the native ABI
	if err := ntstatusCall(procQueryStatistics, unsafe.Pointer(buf)); err != nil {   // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		return nil, err
	}
	return buf, nil
}

// d3dkmQueryAdapterStats returns the number of memory segments and nodes
// (engines) of an adapter.
func d3dkmQueryAdapterStats(luid kmtLUID) (nbSegments uint32, nodeCount uint32, err error) {
	buf, err := d3dkmQueryStatistics(queryStatsAdapter, luid, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("QueryStatistics(ADAPTER): %w", err)
	}
	r := buf._result[:]
	return binary.LittleEndian.Uint32(r[qsoffsetNbSegments:]), binary.LittleEndian.Uint32(r[qsoffsetNodeCount:]), nil
}

// d3dkmQuerySegment reads one memory segment of an adapter.
func d3dkmQuerySegment(luid kmtLUID, segmentID uint32) (d3dkmtSegment, error) {
	buf, err := d3dkmQueryStatistics(queryStatsSegment, luid, segmentID)
	if err != nil {
		return d3dkmtSegment{}, fmt.Errorf("QueryStatistics(SEGMENT %d): %w", segmentID, err)
	}
	r := buf._result[:]
	return d3dkmtSegment{
		Limit:    binary.LittleEndian.Uint64(r[qsoffsetCommitLimit:]),
		Resident: binary.LittleEndian.Uint64(r[qsoffsetBytesResident:]),
		Aperture: binary.LittleEndian.Uint32(r[qsoffsetAperture:]) != 0,
		Props:    binary.LittleEndian.Uint64(r[qsoffsetSegmentProps:]),
	}, nil
}

// d3dkmQueryNodeRunningTime returns the time (100ns units) a node has been
// busy since boot.
func d3dkmQueryNodeRunningTime(luid kmtLUID, nodeID uint32) (uint64, error) {
	buf, err := d3dkmQueryStatistics(queryStatsNode, luid, nodeID)
	if err != nil {
		return 0, fmt.Errorf("QueryStatistics(NODE %d): %w", nodeID, err)
	}
	return binary.LittleEndian.Uint64(buf._result[qsoffsetRunningTime:]), nil
}

// d3dkmtAdapter is an adapter found at enumeration, with the node running
// times from the previous reading for computing utilization.
type d3dkmtAdapter struct {
	luid       kmtLUID
	device     perf.Device
	static     d3dkmtReading // the fields that don't change
	nbSegments uint32
	nodeCount  uint32
	prevNodeRT map[uint32]nodeSample
}

// nodeSample is a node's running time and when it was read.
type nodeSample struct {
	runningTime uint64
	at          time.Time
}

// D3dkmt reads GPU stats on Windows through the D3DKMT kernel thunks in
// gdi32.dll, with utilization from PDH performance counters when available.
// It works with any vendor's driver, but drivers decide which values they
// report. None report power in watts (#1171).
type D3dkmt struct {
	schedule
	log *logmon.Monitor

	mu       sync.Mutex
	adapters []*d3dkmtAdapter // nil until enumerated
	pdh      *pdhGpuUtil
	pdhTried bool
}

var _ perf.Collector = (*D3dkmt)(nil)

func NewD3dkmt(logger *logmon.Monitor) (perf.Monitor, error) {
	if err := initD3DKMT(); err != nil {
		return nil, err
	}
	return &D3dkmt{log: logger}, nil
}

func (d *D3dkmt) Name() string { return config.MonitorD3dkmt }

// Close releases the PDH query.
func (d *D3dkmt) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pdh != nil {
		d.pdh.close()
		d.pdh = nil
	}
	d.pdhTried = false
	return nil
}

func (d *D3dkmt) Collect(ctx context.Context) ([]perf.Metric, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.adapters == nil {
		adapters, err := d.enumerate()
		if err != nil {
			return nil, err
		}
		d.adapters = adapters
	}

	if !d.pdhTried {
		d.pdhTried = true
		pdh, err := initPdhGpuUtil()
		if err != nil {
			d.log.Debugf("d3dkmt: PDH GPU utilization not available: %v", err)
		} else {
			d.pdh = pdh
		}
	}
	var pdhUtil map[kmtLUID]float64
	if d.pdh != nil {
		pdhUtil = pdhAdapterUtil(d.pdh.collect())
	}

	var out []perf.Metric
	opened := 0
	for _, a := range d.adapters {
		hAdapter, err := d3dkmOpenAdapter(a.luid)
		if err != nil {
			continue
		}
		opened++
		r := a.read(hAdapter)
		d3dkmCloseAdapter(hAdapter) // #nosec G104 -- best-effort adapter handle release during iteration; a failed close leaks a handle but cannot corrupt results
		util, utilOK := pdhUtil[a.luid]
		if !utilOK {
			util, utilOK = a.nodeUtil(time.Now())
		}
		out = append(out, d3dkmtMetrics(a.device, r, util, utilOK)...)
	}
	if opened == 0 {
		// enumerate again next time, the adapters may have changed
		d.adapters = nil
		return nil, errors.New("no D3DKMT adapter could be opened")
	}
	return out, nil
}

// enumerate finds the GPUs and their static properties.
func (d *D3dkmt) enumerate() ([]*d3dkmtAdapter, error) {
	infos, err := d3dkmEnumerateAdapters()
	if err != nil {
		return nil, err
	}

	var adapters []*d3dkmtAdapter
	for i, ai := range infos {
		// EnumAdapters2 opens a handle for each adapter.
		if ai.handle != 0 {
			d3dkmCloseAdapter(ai.handle) // #nosec G104 -- best-effort handle release of an enumerated adapter; nothing actionable
		}
		a, err := newD3dkmtAdapter(ai.adapterLUID, len(adapters))
		if err != nil {
			d.log.Debugf("d3dkmt: adapter %d: %v", i, err)
			continue
		}
		if a == nil {
			continue
		}
		adapters = append(adapters, a)
		d.log.Debugf("d3dkmt: adapter %d: id=%s name=%q type=0x%x segments=%d nodes=%d",
			i, a.device.ID, a.device.Name, a.static.AdapterType, a.nbSegments, a.nodeCount)
	}
	if len(adapters) == 0 {
		return nil, errors.New("no usable D3DKMT adapters found")
	}
	return adapters, nil
}

// newD3dkmtAdapter reads an adapter's static properties. It returns nil
// for adapters that are not GPUs to report (see d3dkmtUsableAdapter).
func newD3dkmtAdapter(luid kmtLUID, index int) (*d3dkmtAdapter, error) {
	hAdapter, err := d3dkmOpenAdapter(luid)
	if err != nil {
		return nil, err
	}
	defer d3dkmCloseAdapter(hAdapter)

	var adapterType uint32
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiAdapterType, &adapterType); err != nil {
		return nil, err
	}
	if !d3dkmtUsableAdapter(adapterType) {
		return nil, nil
	}
	nbSegments, nodeCount, err := d3dkmQueryAdapterStats(luid)
	if err != nil {
		return nil, err
	}

	static := d3dkmtReading{
		Name:        d3dkmGetAdapterName(hAdapter),
		AdapterType: adapterType,
		PCI:         d3dkmGetAdapterAddress(hAdapter),
	}
	var sizes d3dkmtSegmentSizeInfo
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiGetSegmentSize, &sizes); err == nil {
		static.SharedSystem = sizes.sharedSystemMemorySize
	}
	var caps d3dkmtAdapterPerfDataCaps
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiAdapterPerfDataCaps, &caps); err == nil {
		static.MaxFanRPM = caps.maxFanRPM
	}
	return &d3dkmtAdapter{
		luid:       luid,
		device:     d3dkmtDevice(index, luid, static),
		static:     static,
		nbSegments: nbSegments,
		nodeCount:  nodeCount,
		prevNodeRT: make(map[uint32]nodeSample),
	}, nil
}

// read takes a reading of the adapter's memory and perf data. Perf data is
// optional for compute only drivers, so without it memory is still read.
func (a *d3dkmtAdapter) read(hAdapter uint32) d3dkmtReading {
	r := a.static
	var perfData d3dkmtAdapterPerfData
	if err := d3dkmQueryAdapterInfo(hAdapter, kmtqaiAdapterPerfData, &perfData); err == nil {
		r.FanRPM = perfData.fanRPM
		r.Power = perfData.power
		r.Temperature = perfData.temperature
	}

	r.Segments = make([]d3dkmtSegment, 0, a.nbSegments)
	for seg := uint32(0); seg < a.nbSegments; seg++ {
		s, err := d3dkmQuerySegment(a.luid, seg)
		if err != nil {
			r.Segments = nil // incomplete, see d3dkmtMemory
			break
		}
		r.Segments = append(r.Segments, s)
	}
	return r
}

// nodeUtil returns the busiest node's utilization since the previous call.
// ok is false on the first call, when there is nothing to compare with.
//
// Each node keeps its own read time, so a node whose query failed last time
// is compared over the full time since it was last read.
func (a *d3dkmtAdapter) nodeUtil(now time.Time) (util float64, ok bool) {
	for node := uint32(0); node < a.nodeCount; node++ {
		cur, err := d3dkmQueryNodeRunningTime(a.luid, node)
		if err != nil {
			continue
		}
		if prev, seen := a.prevNodeRT[node]; seen {
			elapsed100ns := now.Sub(prev.at).Nanoseconds() / 100
			if nodeUtil := d3dkmtNodeUtil(prev.runningTime, cur, elapsed100ns); nodeUtil >= 0 {
				util = max(util, nodeUtil)
				ok = true
			}
		}
		a.prevNodeRT[node] = nodeSample{runningTime: cur, at: now}
	}
	return util, ok
}
