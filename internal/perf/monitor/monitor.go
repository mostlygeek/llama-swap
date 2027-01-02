// Package monitor holds the perf.Monitor implementations that can be named
// in performance.monitors.
//
// Monitors must stay CGO free. A monitor that runs a CLI compiles on every OS
// and returns an error from Collect or Stream when the CLI is missing, so its
// parser tests run on every CI platform. Monitors that need OS APIs use a
// _<goos>.go file with a stub for other platforms.
package monitor

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/ring"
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

// A wrapper can leave output descriptors open in a descendant. Let os/exec
// own both copies so WaitDelay can release them on exit or cancellation.
const monitorWaitDelay = 500 * time.Millisecond

// A stalled query blocks later samples, including stream startup when
// nvidia-smi is reading PCI bus IDs. Keep the timeout off the stream itself.
func queryCommand(parent context.Context, name, bin string, args ...string) ([]byte, error) {
	const timeout = 5 * time.Second
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = monitorWaitDelay
	out, err := cmd.Output()
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s timed out after %s", name, timeout)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

func streamCommand(ctx context.Context, name string, cmd *exec.Cmd, maxLine int, onLine func(string)) error {
	reader, writer := io.Pipe()
	var stderr streamStderr
	cmd.Stdout, cmd.Stderr = writer, &stderr
	cmd.WaitDelay = monitorWaitDelay
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		writer.Close()
		done <- err
	}()

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(nil, maxLine)
	for scanner.Scan() {
		onLine(scanner.Text())
	}
	reader.Close()
	if scanner.Err() != nil {
		// The tool may keep producing samples forever after a failed read.
		_ = cmd.Process.Kill()
	}
	err := <-done
	if ctx.Err() != nil {
		return nil
	}
	if scanner.Err() != nil {
		err = scanner.Err()
	}
	msg := strings.TrimSpace(stderr.String())
	if err != nil && msg != "" {
		return fmt.Errorf("%s exited: %w: %s", name, err, msg)
	}
	if err != nil {
		return fmt.Errorf("%s exited: %w", name, err)
	}
	if msg != "" {
		return fmt.Errorf("%s exited: %s", name, msg)
	}
	return fmt.Errorf("%s exited", name)
}

// A stream can run for days. Keep the startup message and most recent
// diagnostics without retaining every warning until the process exits.
const stderrHalf = 2 * 1024

type streamStderr struct {
	head  [stderrHalf]byte
	tail  ring.Buffer[byte]
	total int64
}

func (s *streamStderr) Write(p []byte) (int, error) {
	n := len(p)
	if s.total < stderrHalf {
		p = p[copy(s.head[s.total:], p):]
	}
	if len(p) > 0 && s.total <= stderrHalf {
		s.tail = ring.NewBuffer[byte](stderrHalf)
	}
	// Earlier bytes in a large write would immediately be overwritten.
	for _, b := range p[max(0, len(p)-stderrHalf):] {
		s.tail.Push(b)
	}
	s.total += int64(n)
	return n, nil
}

func (s *streamStderr) String() string {
	head := string(s.head[:min(s.total, stderrHalf)])
	tail := string(s.tail.Slice())
	if omitted := s.total - 2*stderrHalf; omitted > 0 {
		// The cut may fall in the middle of a UTF-8 character.
		msg := fmt.Sprintf("%s ... [%d bytes omitted] ... %s", head, omitted, tail)
		return strings.ToValidUTF8(msg, "?")
	}
	return head + tail
}
