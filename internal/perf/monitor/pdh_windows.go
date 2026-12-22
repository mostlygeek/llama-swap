//go:build windows

package monitor

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	pdhDLL                          = windows.NewLazySystemDLL("pdh.dll")
	procPdhOpenQuery                = pdhDLL.NewProc("PdhOpenQueryW")
	procPdhAddEnglishCounter        = pdhDLL.NewProc("PdhAddEnglishCounterW")
	procPdhCollectQueryData         = pdhDLL.NewProc("PdhCollectQueryData")
	procPdhGetFormattedCounterArray = pdhDLL.NewProc("PdhGetFormattedCounterArrayW")
	procPdhCloseQuery               = pdhDLL.NewProc("PdhCloseQuery")
)

const (
	pdhFmtDouble = 0x00000200
	pdhMoreData  = 0x800007D2
	pdhNoData    = 0x800007D5
)

type pdhCounterValue struct {
	CStatus uint32
	DblVal  float64
}

type pdhCounterValueItem struct {
	SzName   *uint16
	FmtValue pdhCounterValue
}

func init() {
	var item pdhCounterValueItem
	if unsafe.Sizeof(item) != 24 {
		panic(fmt.Sprintf("pdhCounterValueItem size %d != expected 24 on x64", unsafe.Sizeof(item)))
	}
}

type pdhGpuUtil struct {
	query   uintptr
	counter uintptr
}

// initPdhGpuUtil creates a PDH query for the GPU Engine utilization counter.
// Returns nil with an error if PDH or the counter is unavailable.
func initPdhGpuUtil() (*pdhGpuUtil, error) {
	var query uintptr
	if ret, _, _ := procPdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&query))); ret != 0 { // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		return nil, fmt.Errorf("PdhOpenQuery: 0x%x", ret)
	}

	path, _ := windows.UTF16PtrFromString(`\GPU Engine(*)\Utilization Percentage`)
	var counter uintptr
	if ret, _, _ := procPdhAddEnglishCounter.Call(
		query, uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&counter)), // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
	); ret != 0 {
		procPdhCloseQuery.Call(query) // #nosec G104 -- PDH reports status via its Windows return value, not Go errors; nothing actionable on cleanup
		return nil, fmt.Errorf("PdhAddEnglishCounter(GPU Engine): 0x%x", ret)
	}

	procPdhCollectQueryData.Call(query) // #nosec G104 -- primes the PDH query; PDH_NO_DATA here is expected and handled at read time

	return &pdhGpuUtil{query: query, counter: counter}, nil
}

// close releases the PDH query handle.
func (p *pdhGpuUtil) close() {
	if p.query != 0 {
		procPdhCloseQuery.Call(p.query) // #nosec G104 -- PDH reports status via its Windows return value, not Go errors; nothing actionable on cleanup
		p.query = 0
	}
}

// collect reads the PDH counter and returns the value of each GPU engine
// instance. pdhAdapterUtil turns them into per-adapter utilization.
func (p *pdhGpuUtil) collect() []pdhSample {
	ret, _, _ := procPdhCollectQueryData.Call(p.query)
	if ret != 0 && ret != pdhNoData {
		return nil
	}

	var bufSize uint32
	var itemCount uint32
	ret, _, _ = procPdhGetFormattedCounterArray.Call(
		p.counter, pdhFmtDouble,
		uintptr(unsafe.Pointer(&bufSize)),   // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		uintptr(unsafe.Pointer(&itemCount)), // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		0,
	)
	if ret != pdhMoreData || itemCount == 0 {
		return nil
	}

	buf := make([]byte, bufSize)
	ret, _, _ = procPdhGetFormattedCounterArray.Call(
		p.counter, pdhFmtDouble,
		uintptr(unsafe.Pointer(&bufSize)),   // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		uintptr(unsafe.Pointer(&itemCount)), // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		uintptr(unsafe.Pointer(&buf[0])),    // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
	)
	if ret != 0 {
		return nil
	}

	itemSize := uint32(unsafe.Sizeof(pdhCounterValueItem{}))
	out := make([]pdhSample, 0, itemCount)
	for i := uint32(0); i < itemCount; i++ {
		item := (*pdhCounterValueItem)(unsafe.Pointer(&buf[i*itemSize])) // #nosec G103 -- Win32 LazyProc.Call takes uintptr args; the pointer is used synchronously inside the call
		if item.FmtValue.CStatus != 0 {
			continue
		}
		out = append(out, pdhSample{instance: windows.UTF16PtrToString(item.SzName), value: item.FmtValue.DblVal})
	}
	return out
}
