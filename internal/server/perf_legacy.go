package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/perf"
)

// handleAPIPerformance serves the buffered system/GPU stats in the fork's
// legacy {sys_stats, gpu_stats} shape, which the vanilla Performance page
// renders. The values are translated from the Controller's metric history
// (upstream #1382): each device+metric series contributes its readings to
// the per-tick snapshot arrays.
func (s *Server) handleAPIPerformance(w http.ResponseWriter, r *http.Request) {
	if s.perf == nil || !s.perfAvailable() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": false})
		return
	}

	history, err := s.perf.History(r.Context())
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false, "error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(seriesToLegacySnapshots(history))
}

// legacySysStat / legacyGpuStat mirror the pre-port JSON contract the
// Performance page renders.
type legacySysStat struct {
	Timestamp      time.Time         `json:"timestamp"`
	CpuUtilPerCore []float64         `json:"cpu_util_per_core"`
	MemTotalMB     int               `json:"mem_total_mb"`
	MemUsedMB      int               `json:"mem_used_mb"`
	MemFreeMB      int               `json:"mem_free_mb"`
	SwapTotalMB    int               `json:"swap_total_mb"`
	SwapUsedMB     int               `json:"swap_used_mb"`
	LoadAvg1       float64           `json:"load_avg_1"`
	LoadAvg5       float64           `json:"load_avg_5"`
	LoadAvg15      float64           `json:"load_avg_15"`
	DiskTotalMB    int               `json:"disk_total_mb"`
	DiskFreeMB     int               `json:"disk_free_mb"`
	NetIO          []legacyNetIOStat `json:"net_io"`
}

type legacyNetIOStat struct {
	Name      string `json:"name"`
	BytesRecv uint64 `json:"bytes_recv"`
	BytesSent uint64 `json:"bytes_sent"`
}

type legacyGpuStat struct {
	Timestamp   time.Time `json:"timestamp"`
	ID          int       `json:"id"`
	Name        string    `json:"name"`
	UUID        string    `json:"uuid"`
	TempC       int       `json:"temp_c"`
	VramTempC   int       `json:"vram_temp_c"`
	GpuUtilPct  float64   `json:"gpu_util_pct"`
	MemUtilPct  float64   `json:"mem_util_pct"`
	MemUsedMB   int       `json:"mem_used_mb"`
	MemTotalMB  int       `json:"mem_total_mb"`
	FanSpeedPct float64   `json:"fan_speed_pct"`
	PowerDrawW  float64   `json:"power_draw_w"`
}

// seriesToLegacySnapshots rebuilds per-tick snapshots from one series per
// device+metric: each timestamp in a series contributes its value to the
// snapshot at that tick. System fields share the "system" device tick;
// CPU cores attach by device Index; GPUs keep one snapshot per device.
func seriesToLegacySnapshots(history []perf.Metric) map[string]any {
	type tickKey struct {
		device string
		ts     int64
	}
	sys := map[tickKey]*legacySysStat{}
	gpus := map[string]*legacyGpuStat{}
	sysTicks := []int64{}
	sysSeen := map[int64]bool{}

	setSys := func(ts int64) *legacySysStat {
		k := tickKey{"system", ts}
		st, ok := sys[k]
		if !ok {
			st = &legacySysStat{Timestamp: time.Unix(ts, 0)}
			sys[k] = st
			if !sysSeen[ts] {
				sysSeen[ts] = true
				sysTicks = append(sysTicks, ts)
			}
		}
		return st
	}

	for _, m := range history {
		dev := m.Device()
		ts := m.Time().Unix()
		v := m.Value()
		switch dev.Kind {
		case perf.DeviceSystem:
			st := setSys(ts)
			switch m.Name() {
			case perf.MetricMemTotal:
				st.MemTotalMB = int(v / 1024 / 1024)
			case perf.MetricMemUsed:
				st.MemUsedMB = int(v / 1024 / 1024)
			case perf.MetricMemFree:
				st.MemFreeMB = int(v / 1024 / 1024)
			case perf.MetricSwapTotal:
				st.SwapTotalMB = int(v / 1024 / 1024)
			case perf.MetricSwapUsed:
				st.SwapUsedMB = int(v / 1024 / 1024)
			case perf.MetricLoad1:
				st.LoadAvg1 = v
			case perf.MetricLoad5:
				st.LoadAvg5 = v
			case perf.MetricLoad15:
				st.LoadAvg15 = v
			case perf.MetricDiskTotal:
				st.DiskTotalMB = int(v / 1024 / 1024)
			case perf.MetricDiskFree:
				st.DiskFreeMB = int(v / 1024 / 1024)
			}
		case perf.DeviceCPU:
			st := setSys(ts)
			for len(st.CpuUtilPerCore) <= dev.Index {
				st.CpuUtilPerCore = append(st.CpuUtilPerCore, 0)
			}
			if m.Name() == perf.MetricCPUUtil {
				st.CpuUtilPerCore[dev.Index] = v
			}
		case perf.DeviceNet:
			st := setSys(ts)
			var io *legacyNetIOStat
			for i := range st.NetIO {
				if st.NetIO[i].Name == dev.Name {
					io = &st.NetIO[i]
					break
				}
			}
			if io == nil {
				st.NetIO = append(st.NetIO, legacyNetIOStat{Name: dev.Name})
				io = &st.NetIO[len(st.NetIO)-1]
			}
			switch m.Name() {
			case perf.MetricNetRecv:
				io.BytesRecv = uint64(v)
			case perf.MetricNetSent:
				io.BytesSent = uint64(v)
			}
		case perf.DeviceGPU:
			g, ok := gpus[dev.ID]
			if !ok {
				g = &legacyGpuStat{}
				gpus[dev.ID] = g
				if dev.Index > 0 {
					g.ID = dev.Index
				} else if idx, err := strconv.Atoi(dev.ID[strings.LastIndexByte(dev.ID, ':')+1:]); err == nil {
					g.ID = idx
				}
				g.Name = dev.Name
			}
			g.Timestamp = m.Time()
			switch m.Name() {
			case perf.MetricGPUUtil:
				g.GpuUtilPct = v
			case perf.MetricGPUMemUsed:
				g.MemUsedMB = int(v / 1024 / 1024)
			case perf.MetricGPUMemTotal:
				g.MemTotalMB = int(v / 1024 / 1024)
			case perf.MetricGPUTemp:
				g.TempC = int(v)
			case perf.MetricGPUMemTemp:
				g.VramTempC = int(v)
			case perf.MetricGPUFan:
				g.FanSpeedPct = v
			case perf.MetricGPUPower:
				g.PowerDrawW = v
			}
			if g.MemTotalMB > 0 && g.MemUsedMB > 0 && g.MemUtilPct == 0 {
				g.MemUtilPct = float64(g.MemUsedMB) / float64(g.MemTotalMB) * 100
			}
		}
	}

	sysStats := make([]legacySysStat, 0, len(sysTicks))
	sort.Slice(sysTicks, func(i, j int) bool { return sysTicks[i] < sysTicks[j] })
	for _, ts := range sysTicks {
		if st, ok := sys[tickKey{"system", ts}]; ok {
			sysStats = append(sysStats, *st)
		}
	}

	ids := make([]string, 0, len(gpus))
	for id := range gpus {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	gpuStats := make([]legacyGpuStat, 0, len(ids))
	for _, id := range ids {
		gpuStats = append(gpuStats, *gpus[id])
	}

	return map[string]any{
		"enabled":   true,
		"sys_stats": sysStats,
		"gpu_stats": gpuStats,
	}
}
