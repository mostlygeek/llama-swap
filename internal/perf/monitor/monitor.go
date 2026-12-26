// Package monitor holds the perf.Monitor implementations that can be named
// in performance.monitors.
//
// Monitors must stay CGO free. A monitor that runs a CLI compiles on every OS
// and returns an error from Collect or Stream when the CLI is missing, so its
// parser tests run on every CI platform. Monitors that need OS APIs use a
// _<goos>.go file with a stub for other platforms.
package monitor

import (
	"fmt"
	"math"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

const mib = 1024 * 1024

// New creates the monitor for a performance.monitors entry from the
// performance config and the entry's own settings. It is a perf.Factory.
func New(perfConf config.PerformanceConfig, cfg config.MonitorConfig, logger *logmon.Monitor) (perf.Monitor, error) {
	if cfg.Settings == nil {
		var err error
		if cfg, err = config.NewMonitorConfig(cfg.Use); err != nil {
			return nil, err
		}
	}
	m, err := newMonitor(cfg, logger)
	if err != nil {
		return nil, err
	}

	sched := schedule{
		every:         perfConf.MonitorEvery(cfg),
		requireActive: perfConf.MonitorRequiresActiveModel(cfg),
	}
	if s, ok := m.(scheduler); ok {
		sched = s.scheduleFor(perfConf, cfg)
	}
	if s, ok := m.(interface{ setSchedule(schedule) }); ok {
		s.setSchedule(sched)
	}
	return m, nil
}

func newMonitor(cfg config.MonitorConfig, logger *logmon.Monitor) (perf.Monitor, error) {
	switch s := cfg.Settings.(type) {
	case *config.SysmonSettings:
		return NewSysmon(), nil
	case *config.NvidiaSmiSettings:
		return NewNvidiaSmi(*s), nil
	case *config.RocmSmiSettings:
		return NewRocmSmi(*s), nil
	case *config.LactdSettings:
		return NewLactd(*s), nil
	case *config.MactopSettings:
		return NewMactop(*s), nil
	case *config.IoregSettings:
		return NewIoreg(), nil
	case *config.D3dkmtSettings:
		return NewD3dkmt(logger)
	case *config.SysfsSettings:
		return NewSysfs(), nil
	case *config.XpuSmiSettings:
		return NewXpuSmi(*s), nil
	case *config.DmonSettings:
		return NewDmon(*s), nil
	case *config.TestdataSmiSettings:
		return NewTestdataSmi(*s)
	default:
		return nil, fmt.Errorf("monitor %q has unsupported settings type %T", cfg.Use, cfg.Settings)
	}
}

// schedule is when a monitor runs. Monitors embed it to implement Every and
// RequiresActiveModel of perf.Monitor; New fills it in.
type schedule struct {
	every         time.Duration
	requireActive bool
}

func (s schedule) Every() time.Duration        { return s.every }
func (s schedule) RequiresActiveModel() bool   { return s.requireActive }
func (s *schedule) setSchedule(sched schedule) { *s = sched }

// scheduler is implemented by monitors that do not follow the usual rule,
// where a monitor's own every and disableIdlePause settings override the
// global ones.
type scheduler interface {
	scheduleFor(perfConf config.PerformanceConfig, cfg config.MonitorConfig) schedule
}

// gpuMetrics builds GPU metrics for one device. Each add call takes a value
// and whether it was reported, so unreported values are left out.
type gpuMetrics struct {
	device perf.Device
	out    []perf.Metric
}

func newGPUMetrics(device perf.Device) *gpuMetrics {
	device.Kind = perf.DeviceGPU
	return &gpuMetrics{device: device}
}

func (g *gpuMetrics) add(name string, value float64, ok bool, unit perf.Unit) {
	if ok {
		g.out = append(g.out, perf.NewMetric(name, g.device, value, unit))
	}
}

func (g *gpuMetrics) addPowerLimit(watts float64) {
	g.add(perf.MetricGPUPowerLimit, watts, watts > 0 && !math.IsInf(watts, 1), perf.UnitWatts)
}
