package perf

import (
	"errors"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var gpu1 = Device{Kind: DeviceGPU, ID: "pci:0000:05:00.0", Name: "GPU 1"}

// newAutoController returns a Controller that auto detects the given fakes,
// in order.
func newAutoController(t *testing.T, conf config.PerformanceConfig, mons ...Monitor) *Controller {
	t.Helper()
	c := newTestController(t, conf, mons...)
	detected := c.conf.Monitors
	c.conf.Monitors = nil
	c.auto = func() []config.MonitorConfig { return detected }
	return c
}

// learn ticks the Controller through one round of learning, after every
// running monitor has finished its first call.
func learn(t *testing.T, c *Controller, now time.Time) {
	t.Helper()
	waitForAttempts(t, c)
	for range learnRounds {
		c.tick(now)
	}
}

// waitForAttempts waits until every running monitor has reported or failed
// at least once, so learning sees each monitor's readings rather than the
// order in which their goroutines happened to run.
func waitForAttempts(t *testing.T, c *Controller) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, r := range c.runners {
			if r.cancel != nil && !r.attempted {
				return false
			}
		}
		return true
	}, 2*time.Second, 5*time.Millisecond)
}

func monitorStates(c *Controller) map[string]string {
	monitors, _ := c.Monitors()
	out := make(map[string]string)
	for _, m := range monitors {
		switch {
		case m.Pruned:
			out[m.Name] = "pruned"
		case m.Running:
			out[m.Name] = "running"
		default:
			out[m.Name] = "stopped"
		}
	}
	return out
}

func learning(c *Controller) bool {
	_, l := c.Monitors()
	return l
}

func sysmonFake() *fakeCollector {
	return &fakeCollector{name: config.MonitorSysmon, read: func() []Metric {
		return []Metric{NewMetric(MetricMemUsed, Device{Kind: DeviceSystem, ID: "system"}, 1, UnitBytes)}
	}}
}

func TestController_PrunesCoveredMonitors(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40), gpuMetric(MetricGPUFan, 30)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41), gpuMetric(MetricGPUFan, 31), gpuMetric(MetricGPUPower, 10)}
	}}
	c := newAutoController(t, alwaysOn, sysmonFake(), lactd, rocm)
	c.Start()
	waitForMetrics(t, c, 4)
	waitForAttempts(t, c)
	assert.True(t, learning(c))

	now := time.Now()
	c.tick(now)
	c.tick(now)
	assert.True(t, learning(c), "still learning before learnRounds ticks")

	c.tick(now)
	assert.False(t, learning(c))
	assert.Equal(t, map[string]string{
		config.MonitorSysmon:  "running",
		config.MonitorRocmSmi: "pruned",
		config.MonitorLactd:   "running",
	}, monitorStates(c))
	assert.Equal(t, map[string]string{
		MetricMemUsed:  "1/sysmon",
		MetricGPUTemp:  "41/lactd",
		MetricGPUFan:   "31/lactd",
		MetricGPUPower: "10/lactd",
	}, snapshotValues(t, c), "pruning loses no metrics")
}

func TestController_AutoFirstMonitorWins(t *testing.T) {
	// auto detected monitors are in order of preference: lactd only adds
	// the power sysfs does not report
	sysfs := &fakeCollector{name: config.MonitorSysfs, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40), gpuMetric(MetricGPUFan, 30)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41), gpuMetric(MetricGPUPower, 10)}
	}}
	c := newAutoController(t, alwaysOn, sysfs, lactd)
	c.Start()
	waitForMetrics(t, c, 3)
	assert.Equal(t, map[string]string{
		MetricGPUTemp:  "40/sysfs",
		MetricGPUFan:   "30/sysfs",
		MetricGPUPower: "10/lactd",
	}, snapshotValues(t, c))

	learn(t, c, time.Now())
	assert.Equal(t, map[string]string{
		config.MonitorSysfs: "running",
		config.MonitorLactd: "running",
	}, monitorStates(c), "lactd adds power")
}

func TestController_KeepsMonitorWithUniqueMetric(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40), gpuMetric(MetricGPUFan, 30)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41)}
	}}
	c := newAutoController(t, alwaysOn, lactd, rocm)
	c.Start()
	waitForMetrics(t, c, 2)
	learn(t, c, time.Now())

	assert.Equal(t, map[string]string{
		config.MonitorRocmSmi: "running",
		config.MonitorLactd:   "running",
	}, monitorStates(c))
}

func TestController_PrunesMonitorThatReportsNothing(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, err: errors.New("not found")}
	c := newAutoController(t, alwaysOn, sysmonFake(), rocm)
	c.Start()
	waitForMetrics(t, c, 1)
	learn(t, c, time.Now())
	assert.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])
}

func TestController_ConfiguredMonitorsAreNotPruned(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41)}
	}}
	c := newTestController(t, alwaysOn, rocm, lactd)
	c.Start()
	waitForMetrics(t, c, 1)
	learn(t, c, time.Now())

	assert.False(t, learning(c))
	assert.Equal(t, map[string]string{
		config.MonitorRocmSmi: "running",
		config.MonitorLactd:   "running",
	}, monitorStates(c))
}

func TestController_RelearnsWhenGPUsChange(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41)}
	}}
	c := newAutoController(t, alwaysOn, lactd, rocm)
	c.Start()
	waitForMetrics(t, c, 1)
	now := time.Now()
	learn(t, c, now)
	require.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])

	c.tick(now)
	assert.False(t, learning(c), "no change, no learning")

	// an external GPU is plugged in
	lactd.mu.Lock()
	lactd.read = func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41), NewMetric(MetricGPUTemp, gpu1, 30, UnitCelsius)}
	}
	lactd.mu.Unlock()
	c.runCollectorOnce(t, c.runners[0])
	c.tick(now)
	assert.True(t, learning(c))
	assert.Equal(t, "running", monitorStates(c)[config.MonitorRocmSmi])

	learn(t, c, now)
	require.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])

	// the kept monitor starts failing, so its GPUs disappear
	lactd.mu.Lock()
	lactd.err = errors.New("socket closed")
	lactd.mu.Unlock()
	c.runCollectorOnce(t, c.runners[0])
	c.tick(now)
	assert.True(t, learning(c))
	assert.Equal(t, "running", monitorStates(c)[config.MonitorRocmSmi])
}

func TestController_RelearnsPeriodically(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41)}
	}}
	c := newAutoController(t, alwaysOn, lactd, rocm)
	c.Start()
	waitForMetrics(t, c, 1)
	now := time.Now()
	learn(t, c, now)
	require.False(t, learning(c))
	require.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])

	// keep lactd's reading fresh at the later time
	c.mu.Lock()
	c.runners[0].reportedAt = now.Add(relearnEvery)
	c.mu.Unlock()
	c.tick(now.Add(relearnEvery))
	assert.True(t, learning(c))
	assert.Equal(t, "running", monitorStates(c)[config.MonitorRocmSmi])
}

func TestController_LearningWaitsForActiveModel(t *testing.T) {
	rocm := &fakeCollector{name: config.MonitorRocmSmi, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 40)}
	}}
	lactd := &fakeCollector{name: config.MonitorLactd, read: func() []Metric {
		return []Metric{gpuMetric(MetricGPUTemp, 41)}
	}}
	c := newAutoController(t, config.PerformanceConfig{}, lactd, rocm)
	c.Start()
	learn(t, c, time.Now())
	assert.True(t, learning(c), "nothing to learn from without an active model")

	c.SetActive(true)
	waitForMetrics(t, c, 1)
	learn(t, c, time.Now())
	assert.False(t, learning(c))
	assert.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])

	// the GPUs disappear while no model is loaded, which is not a change
	c.SetActive(false)
	c.tick(time.Now())
	assert.False(t, learning(c), "kept monitors waiting for a model do not trigger learning")

	// a pruned monitor stays stopped across model loads
	c.SetActive(true)
	assert.Equal(t, "pruned", monitorStates(c)[config.MonitorRocmSmi])
}
