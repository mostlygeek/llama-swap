package perf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// alwaysOn keeps monitors running while no model is loaded, for tests that
// are not about pausing while idle.
var alwaysOn = config.PerformanceConfig{DisableIdlePause: true}

var gpu0 = Device{Kind: DeviceGPU, ID: "pci:0000:03:00.0", Name: "GPU 0"}

// fakeSchedule implements Every and RequiresActiveModel for the fakes. The
// test factory fills it in with the usual rule.
type fakeSchedule struct {
	every         time.Duration
	requireActive bool
}

func (f *fakeSchedule) Every() time.Duration      { return f.every }
func (f *fakeSchedule) RequiresActiveModel() bool { return f.requireActive }

func (f *fakeSchedule) setSchedule(p config.PerformanceConfig, mc config.MonitorConfig) {
	f.every, f.requireActive = p.MonitorEvery(mc), p.MonitorRequiresActiveModel(mc)
}

// fakeCollector returns the metrics from read, or err.
type fakeCollector struct {
	fakeSchedule
	name   string
	mu     sync.Mutex
	read   func() []Metric
	err    error
	calls  atomic.Int32
	closed atomic.Bool
}

func (f *fakeCollector) Name() string { return f.name }

func (f *fakeCollector) Collect(context.Context) ([]Metric, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.read(), nil
}

func (f *fakeCollector) Close() error {
	f.closed.Store(true)
	return nil
}

// fakeStreamer emits one reading per Stream call, then fails or waits for
// ctx.
type fakeStreamer struct {
	fakeSchedule
	name    string
	metrics []Metric
	fail    bool
	starts  atomic.Int32
}

func (f *fakeStreamer) Name() string { return f.name }

func (f *fakeStreamer) Stream(ctx context.Context, _ time.Duration, emit func([]Metric)) error {
	f.starts.Add(1)
	emit(f.metrics)
	if f.fail {
		return errors.New("exited")
	}
	<-ctx.Done()
	return nil
}

func gpuMetric(name string, v float64) Metric {
	return NewMetric(name, gpu0, v, UnitNone)
}

// newTestController returns a Controller whose monitors are the given fakes,
// configured in order.
func newTestController(t *testing.T, conf config.PerformanceConfig, mons ...Monitor) *Controller {
	t.Helper()
	byName := make(map[string]Monitor)
	for _, m := range mons {
		byName[m.Name()] = m
		mc, err := config.NewMonitorConfig(m.Name())
		require.NoError(t, err)
		conf.Monitors = append(conf.Monitors, mc)
	}
	if conf.Every == 0 {
		conf.Every = config.MinPerformanceEvery
	}
	factory := func(p config.PerformanceConfig, mc config.MonitorConfig, _ *logmon.Monitor) (Monitor, error) {
		m, ok := byName[mc.Use]
		if !ok {
			return nil, fmt.Errorf("no fake for %s", mc.Use)
		}
		m.(interface {
			setSchedule(config.PerformanceConfig, config.MonitorConfig)
		}).setSchedule(p, mc)
		return m, nil
	}
	c, err := NewController(conf, factory, logmon.NewWriter(io.Discard))
	require.NoError(t, err)
	c.wait = func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil }
	t.Cleanup(c.Stop)
	return c
}

func snapshotValues(t *testing.T, c *Controller) map[string]string {
	t.Helper()
	metrics, err := c.Snapshot(context.Background())
	require.NoError(t, err)
	out := make(map[string]string)
	for _, m := range metrics {
		out[m.Name()] = fmt.Sprintf("%g/%s", m.Value(), m.Source())
	}
	return out
}

func waitForMetrics(t *testing.T, c *Controller, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		m, _ := c.Snapshot(context.Background())
		return len(m) == n
	}, 2*time.Second, 5*time.Millisecond)
}

func TestController_LaterMonitorWins(t *testing.T) {
	// nvidia-smi is listed after rocm-smi, so its temperature wins. Metrics
	// only one of them reports are kept.
	first := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40), gpuMetric(MetricGPUFan, 30)}
	}}
	second := &fakeCollector{name: config.MonitorNvidiaSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50), gpuMetric(MetricGPUPower, 200)}
	}}
	c := newTestController(t, alwaysOn, first, second)
	c.Start()
	waitForMetrics(t, c, 3)

	assert.Equal(t, map[string]string{
		MetricGPUTemp:  "50/nvidia-smi",
		MetricGPUFan:   "30/rocm-smi",
		MetricGPUPower: "200/nvidia-smi",
	}, snapshotValues(t, c))
}

func TestController_DisabledReturnsErr(t *testing.T) {
	c := newTestController(t, config.PerformanceConfig{Disabled: true})
	c.Start()
	assert.False(t, c.Enabled())
	_, err := c.Snapshot(context.Background())
	assert.ErrorIs(t, err, ErrDisabled)
	_, err = c.History(context.Background(), time.Time{})
	assert.ErrorIs(t, err, ErrDisabled)
}

func TestController_PausesWhileIdle(t *testing.T) {
	sys := &fakeCollector{name: config.MonitorSysmon, read: func() []Metric {
		return []Metric{NewMetric(MetricMemUsed, Device{Kind: DeviceSystem, ID: "system"}, 1, UnitBytes)}
	}}
	gpu := &fakeCollector{name: config.MonitorNvidiaSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50)}
	}}
	c := newTestController(t, config.PerformanceConfig{}, sys, gpu)
	// sysmon opts out of pausing while idle
	yes := true
	c.conf.Monitors[0].Settings.(*config.SysmonSettings).DisableIdlePause = &yes

	c.Start()
	waitForMetrics(t, c, 1)
	assert.Zero(t, gpu.calls.Load(), "GPU monitor must not run without an active model")

	c.SetActive(true)
	waitForMetrics(t, c, 2)

	// stopping drops the GPU readings right away
	c.SetActive(false)
	assert.Equal(t, map[string]string{MetricMemUsed: "1/sysmon"}, snapshotValues(t, c))
}

// fastCollector polls every few milliseconds, so tests can watch the real
// collector loop.
type fastCollector struct{ *fakeCollector }

func (f fastCollector) setSchedule(config.PerformanceConfig, config.MonitorConfig) {
	f.every = 5 * time.Millisecond
}

func TestController_CollectErrorClearsReadings(t *testing.T) {
	gpu := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50)}
	}}
	c := newTestController(t, alwaysOn, fastCollector{gpu})
	c.Start()
	waitForMetrics(t, c, 1)

	gpu.mu.Lock()
	gpu.err = errors.New("rocm-smi: exit status 1")
	gpu.mu.Unlock()
	waitForMetrics(t, c, 0)
}

// runCollectorOnce runs one Collect for r the way runCollector does.
func (c *Controller) runCollectorOnce(t *testing.T, r *runner) {
	t.Helper()
	c.mu.Lock()
	gen := r.gen
	c.mu.Unlock()
	metrics, err := r.mon.(Collector).Collect(context.Background())
	if err != nil {
		c.clear(r, gen)
		return
	}
	c.report(r, gen, metrics)
}

func TestController_StreamerRestarts(t *testing.T) {
	s := &fakeStreamer{name: config.MonitorNvidiaSmi, metrics: []Metric{gpuMetric(MetricGPUTemp, 50)}, fail: true}
	c := newTestController(t, alwaysOn, s)
	c.Start()
	require.Eventually(t, func() bool { return s.starts.Load() >= 3 }, 2*time.Second, 5*time.Millisecond)
}

func TestController_StreamerStopsWithController(t *testing.T) {
	s := &fakeStreamer{name: config.MonitorMactop, metrics: []Metric{gpuMetric(MetricGPUTemp, 50)}}
	c := newTestController(t, alwaysOn, s)
	c.Start()
	waitForMetrics(t, c, 1)
	c.Stop()
	assert.Equal(t, int32(1), s.starts.Load())
}

func TestController_HistoryStoresEachReadingOnce(t *testing.T) {
	var value atomic.Int32
	gpu := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, float64(value.Load()))}
	}}
	c := newTestController(t, alwaysOn, gpu)
	c.Start()
	waitForMetrics(t, c, 1)

	// two ticks without a new reading store it once
	c.tick(time.Now())
	c.tick(time.Now())
	history, err := c.History(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, history, 1)

	value.Store(7)
	c.runCollectorOnce(t, c.runners[0])
	c.tick(time.Now())
	history, _ = c.History(context.Background(), time.Time{})
	require.Len(t, history, 2)
	assert.Equal(t, 7.0, history[1].Value())
	assert.Equal(t, config.MonitorRocmSmi, history[1].Source())
	assert.False(t, history[1].Time().IsZero())
}

func TestController_HistoryWithinCursorMillisecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTestController(t, alwaysOn)
		defer c.log.Close()
		a := &runner{name: config.MonitorRocmSmi, every: c.conf.Every}
		b := &runner{name: config.MonitorNvidiaSmi, every: c.conf.Every}
		c.runners = []*runner{a, b}

		time.Sleep(100 * time.Microsecond)
		c.report(a, a.gen, []Metric{gpuMetric(MetricGPUTemp, 42)})
		c.tick(time.Now())
		first, err := c.History(t.Context(), time.Time{})
		require.NoError(t, err)
		require.Len(t, first, 1)
		cursor := first[0].Time().UnixMilli()

		// The page has already advanced to this millisecond. Its next
		// request must still be able to see the other monitor's reading.
		time.Sleep(200 * time.Microsecond)
		c.report(b, b.gen, []Metric{gpuMetric(MetricGPUFan, 30)})
		c.tick(time.Now())
		c.tick(time.Now())
		next, err := c.History(t.Context(), time.UnixMilli(cursor+1))
		require.NoError(t, err)
		require.Len(t, next, 1)
		assert.Equal(t, config.MonitorNvidiaSmi, next[0].Source())
		assert.Equal(t, cursor+1, next[0].Time().UnixMilli())
	})
}

func TestController_HistoryDelayedTicks(t *testing.T) {
	c := newTestController(t, alwaysOn)
	defer c.log.Close()
	r := &runner{name: config.MonitorRocmSmi, every: c.conf.Every}
	c.runners = []*runner{r}
	c.report(r, r.gen, []Metric{gpuMetric(MetricGPUTemp, 42)})
	at := r.reportedAt

	// Both pending ticks predate the reading. The first stores it, and
	// the second must not make it eligible for the next tick again.
	c.tick(at.Add(-2 * r.every))
	c.tick(at.Add(-r.every))
	c.tick(at)

	c.report(r, r.gen, []Metric{gpuMetric(MetricGPUTemp, 43)})
	c.tick(at.Add(r.every))
	history, err := c.History(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, history, 2)
	assert.Equal(t, 42.0, history[0].Value())
	assert.Equal(t, 43.0, history[1].Value())
}

func TestController_StaleReadingsAreDropped(t *testing.T) {
	gpu := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50)}
	}}
	c := newTestController(t, alwaysOn, gpu)
	c.Start()
	waitForMetrics(t, c, 1)

	c.mu.Lock()
	defer c.mu.Unlock()
	later := time.Now().Add(staleAfter*c.runners[0].every + time.Second)
	assert.Empty(t, c.mergeLocked(later))
}

func TestController_UpdateConfigRestartsAndCloses(t *testing.T) {
	gpu := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50)}
	}}
	c := newTestController(t, alwaysOn, gpu)
	c.Start()
	waitForMetrics(t, c, 1)

	// unchanged config is a no-op
	c.UpdateConfig(c.conf)
	assert.False(t, gpu.closed.Load())

	newConf := c.conf
	newConf.Disabled = true
	c.UpdateConfig(newConf)
	assert.True(t, gpu.closed.Load())
	assert.False(t, c.Enabled())

	newConf.Disabled = false
	c.UpdateConfig(newConf)
	assert.True(t, c.Enabled())
	waitForMetrics(t, c, 1)
}

func TestController_FactoryErrorSkipsMonitor(t *testing.T) {
	gpu := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 50)}
	}}
	c := newTestController(t, alwaysOn, gpu)
	lactd, _ := config.NewMonitorConfig(config.MonitorLactd) // no fake: factory fails
	c.conf.Monitors = append([]config.MonitorConfig{lactd}, c.conf.Monitors...)
	c.Start()
	waitForMetrics(t, c, 1)
	assert.Len(t, c.runners, 1)
}

func TestController_AutoWhenNoMonitors(t *testing.T) {
	c := newTestController(t, alwaysOn)
	called := false
	c.auto = func() []config.MonitorConfig {
		called = true
		return nil
	}
	c.Start()
	assert.True(t, called)
}

// fakeBackfiller is a collector that also backfills one metric per interval.
type fakeBackfiller struct {
	fakeCollector
	from, to time.Time
}

func (f *fakeBackfiller) Backfill(from, to time.Time, every time.Duration) [][]Metric {
	f.from, f.to = from, to
	var out [][]Metric
	for t := from; t.Before(to); t = t.Add(every) {
		out = append(out, []Metric{NewMetricAt(MetricGPUTemp, gpu0, 40, UnitCelsius, t)})
	}
	return out
}

// History is limited by time, not only by the number of stored ticks.
func TestController_HistoryDropsOldReadings(t *testing.T) {
	c := newTestController(t, alwaysOn)
	old := NewMetricAt(MetricGPUTemp, gpu0, 40, UnitCelsius, time.Now().Add(-2*historyWindow))
	recent := NewMetricAt(MetricGPUTemp, gpu0, 50, UnitCelsius, time.Now())
	c.history.Push([]Metric{old})
	c.history.Push([]Metric{recent})

	history, err := c.History(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, 50.0, history[0].Value())
}

func TestController_HistorySince(t *testing.T) {
	c := newTestController(t, alwaysOn)
	defer c.log.Close()
	since := time.Now().Add(-time.Minute)
	before := NewMetricAt(MetricGPUTemp, gpu0, 40, UnitCelsius, since.Add(-time.Second))
	at := NewMetricAt(MetricGPUTemp, gpu0, 42, UnitCelsius, since)
	newer := NewMetricAt(MetricGPUTemp, gpu0, 45, UnitCelsius, since.Add(time.Second))
	c.history.Push([]Metric{at, before})
	c.history.Push([]Metric{newer})

	got, err := c.History(t.Context(), since)
	require.NoError(t, err)
	assert.Equal(t, []Metric{at, newer}, got)

	got, err = c.History(t.Context(), since.Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestController_Backfill(t *testing.T) {
	b := &fakeBackfiller{fakeCollector: fakeCollector{name: config.MonitorTestdataSmi, read: func() []Metric { return nil }}}
	c := newTestController(t, alwaysOn, b)
	c.Start()

	history, err := c.History(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, history, historyCapacity(config.MinPerformanceEvery))
	assert.Equal(t, historyWindow, b.to.Sub(b.from))
	assert.Equal(t, config.MonitorTestdataSmi, history[0].Source())
	assert.Equal(t, b.from, history[0].Time())

	// a restart keeps the history instead of backfilling again
	c.Stop()
	b.from = time.Time{}
	c.Start()
	assert.True(t, b.from.IsZero())
}
