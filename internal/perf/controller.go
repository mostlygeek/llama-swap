package perf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/ring"
)

// ErrDisabled is returned by Snapshot and History when performance.disabled
// is true.
var ErrDisabled = errors.New("performance monitoring is disabled")

// historyWindow is how much history the Controller keeps.
const historyWindow = time.Hour

// A Streamer that stops is restarted after streamRestartDelay. The delay
// doubles on each consecutive failure up to streamRestartMaxDelay, and starts
// over once the stream produced a reading.
const (
	streamRestartDelay    = 5 * time.Second
	streamRestartMaxDelay = 30 * time.Second
)

// staleAfter is how many intervals a monitor's last reading is used for
// before it is treated as gone, e.g. because its tool hung.
const staleAfter = 3

// Factory creates the Monitor for one performance.monitors entry, given the
// performance config and the entry, whose settings may be empty.
type Factory func(perf config.PerformanceConfig, cfg config.MonitorConfig, logger *logmon.Monitor) (Monitor, error)

// Controller runs the configured monitors, merges their readings, and keeps
// an hour of history. It outlives config reloads; call UpdateConfig with the
// new configuration.
type Controller struct {
	log     *logmon.Monitor
	factory Factory

	// auto builds the monitor list when performance.monitors is empty, and
	// wait sleeps before a stream restart. Tests replace both.
	auto func() []config.MonitorConfig
	wait func(ctx context.Context, d time.Duration) bool

	mu       sync.Mutex
	conf     config.PerformanceConfig
	active   bool
	runners  []*runner
	prune    pruneState // auto detection and the monitors it keeps
	history  ring.Buffer[[]Metric]
	lastTick time.Time
	runCtx   context.Context    // parent of the running monitors
	cancel   context.CancelFunc // cancels runCtx; nil while stopped
	wg       sync.WaitGroup
}

// runner is one running monitor.
type runner struct {
	name          string
	mon           Monitor
	every         time.Duration
	requireActive bool

	// Guarded by Controller.mu.
	cancel     context.CancelFunc // nil while the monitor is not running
	ctx        context.Context    // latest requested run, nil once its worker exits
	gen        int                // bumped on every start and stop
	latest     []Metric
	reportedAt time.Time
	// attempted is set once a reading or a failure came back since the
	// monitor started, so learning does not count a slow first call as
	// reporting nothing.
	attempted bool

	// pruned is set when every metric the auto detected monitor reported
	// while learning was also reported by a monitor before it. seen and
	// rounds track what it reported while learning.
	pruned bool
	seen   map[metricKey]struct{}
	rounds int
}

// NewController returns a stopped Controller. factory creates monitors from
// their config, normally monitor.New.
func NewController(conf config.PerformanceConfig, factory Factory, logger *logmon.Monitor) (*Controller, error) {
	if logger == nil {
		return nil, errors.New("logger is required")
	}
	if factory == nil {
		return nil, errors.New("monitor factory is required")
	}
	if conf.Every < config.MinPerformanceEvery {
		conf.Every = config.MinPerformanceEvery
	}
	return &Controller{
		log:     logger,
		factory: factory,
		auto:    Auto,
		wait:    waitOrDone,
		conf:    conf,
		history: ring.NewBuffer[[]Metric](historyCapacity(conf.Every)),
	}, nil
}

func historyCapacity(every time.Duration) int {
	return max(1, int(historyWindow/every))
}

// Enabled reports whether performance monitoring is turned on.
func (c *Controller) Enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.conf.Disabled
}

// Start creates the monitors and starts collecting. It does nothing when
// already started or when monitoring is disabled.
func (c *Controller) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil || c.conf.Disabled {
		return
	}

	monitors := c.conf.Monitors
	auto := len(monitors) == 0
	if auto {
		monitors = c.auto()
		c.log.Infof("performance: auto detected monitors: %s", monitorNames(monitors))
	}

	c.runners = c.runners[:0]
	for _, mc := range monitors {
		mon, err := c.factory(c.conf, mc, c.log)
		if err != nil {
			c.log.Warnf("performance: monitor %s not started: %v", mc.Use, err)
			continue
		}
		every := mon.Every()
		if every <= 0 {
			every = c.conf.Every
		}
		c.runners = append(c.runners, &runner{
			name:          mc.Use,
			mon:           mon,
			every:         every,
			requireActive: mon.RequiresActiveModel(),
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	c.runCtx, c.cancel = ctx, cancel

	c.backfillLocked(time.Now())

	c.prune = pruneState{auto: auto}
	if auto {
		c.startLearningLocked()
	}
	for _, r := range c.runners {
		if c.shouldRun(r) {
			c.startRunner(ctx, r)
		}
	}

	c.wg.Add(1)
	go c.tickLoop(ctx, c.conf.Every)
}

// Stop stops all monitors, waits for them to exit, and closes the ones that
// implement io.Closer. History is kept.
func (c *Controller) Stop() {
	c.mu.Lock()
	if c.cancel == nil {
		c.mu.Unlock()
		return
	}
	c.cancel()
	c.cancel, c.runCtx = nil, nil
	var closers []io.Closer
	for _, r := range c.runners {
		c.stopRunner(r)
		if cl, ok := r.mon.(io.Closer); ok {
			closers = append(closers, cl)
		}
	}
	c.runners = nil
	c.mu.Unlock()

	c.wg.Wait()
	for _, cl := range closers {
		if err := cl.Close(); err != nil {
			c.log.Debugf("performance: closing monitor: %v", err)
		}
	}
}

// UpdateConfig applies a new configuration, restarting the monitors and
// clearing history if it changed.
func (c *Controller) UpdateConfig(conf config.PerformanceConfig) {
	if conf.Every < config.MinPerformanceEvery {
		conf.Every = config.MinPerformanceEvery
	}

	c.mu.Lock()
	changed := !reflect.DeepEqual(c.conf, conf)
	c.mu.Unlock()
	if !changed {
		return
	}

	c.Stop()
	c.mu.Lock()
	c.conf = conf
	c.history = ring.NewBuffer[[]Metric](historyCapacity(conf.Every))
	c.lastTick = time.Time{}
	c.mu.Unlock()
	c.Start()
}

// SetActive tells the Controller whether a model is loaded. Monitors that
// require an active model run only while it is true. Their readings are
// dropped when they stop.
func (c *Controller) SetActive(active bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == active {
		return
	}
	c.active = active
	if c.cancel == nil {
		return
	}

	for _, r := range c.runners {
		if !r.requireActive {
			continue
		}
		if c.shouldRun(r) {
			c.startRunner(c.runCtx, r)
		} else {
			c.stopRunner(r)
		}
	}
}

// Snapshot returns the latest value of every metric, merged across monitors.
// When monitors report the same metric for the same device, the one listed
// later in performance.monitors wins. Auto detected monitors are listed in
// order of preference, so the first one wins instead.
func (c *Controller) Snapshot(ctx context.Context) ([]Metric, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conf.Disabled {
		return nil, ErrDisabled
	}
	return c.mergeLocked(time.Now()), nil
}

// History returns the stored metrics from the last hour, oldest first. A
// reading is stored once, by the first snapshot taken after it arrived.
func (c *Controller) History(ctx context.Context) ([]Metric, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conf.Disabled {
		return nil, ErrDisabled
	}
	// The buffer counts ticks, and ticks without readings are not stored,
	// so it can hold more than historyWindow when monitors run less often
	// than every tick or stop while no model is loaded. Leave out the rest.
	cutoff := time.Now().Add(-historyWindow - c.conf.Every)
	var out []Metric
	for _, tick := range c.history.Slice() {
		for _, m := range tick {
			if !m.Time().Before(cutoff) {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func (c *Controller) shouldRun(r *runner) bool {
	return !r.pruned && (!r.requireActive || c.active)
}

// startRunner starts r if it is not running. c.mu must be held.
func (c *Controller) startRunner(parent context.Context, r *runner) {
	if r.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.gen++
	// An idle monitor can be resumed before its previous run has finished
	// cleaning up. Let the existing worker pick up only the latest request.
	busy := r.ctx != nil
	r.ctx = ctx
	if busy {
		return
	}
	gen := r.gen
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			if ctx.Err() == nil {
				c.run(ctx, r, gen)
			}
			c.mu.Lock()
			if r.cancel == nil || r.gen == gen {
				r.ctx = nil
				c.mu.Unlock()
				return
			}
			ctx, gen = r.ctx, r.gen
			c.mu.Unlock()
		}
	}()
}

// stopRunner stops r and drops its readings. c.mu must be held.
func (c *Controller) stopRunner(r *runner) {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	r.gen++
	r.latest = nil
	r.reportedAt = time.Time{}
	r.attempted = false
}

// report stores a reading from r. Readings from a run that was since stopped
// are ignored.
func (c *Controller) report(r *runner, gen int, metrics []Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.gen != gen {
		return
	}

	// tick stores readings stamped after the previous tick. Windows' clock
	// advances in steps of up to ~16ms, so a reading that arrives just after
	// a tick can get the tick's exact time and would never be stored.
	now := time.Now()
	if !now.After(c.lastTick) {
		now = c.lastTick.Add(time.Nanosecond)
	}
	stamped := make([]Metric, len(metrics))
	for i, m := range metrics {
		stamped[i] = stamp(m, r.name, now)
	}
	r.latest = stamped
	r.reportedAt = now
	r.attempted = true
}

// clear drops r's readings, e.g. after its stream failed.
func (c *Controller) clear(r *runner, gen int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.gen != gen {
		return
	}
	r.latest = nil
	r.reportedAt = time.Time{}
	r.attempted = true
}

func (c *Controller) run(ctx context.Context, r *runner, gen int) {
	switch m := r.mon.(type) {
	case Streamer:
		c.runStreamer(ctx, r, gen, m)
	case Collector:
		c.runCollector(ctx, r, gen, m)
	default:
		c.log.Errorf("performance: monitor %s is neither a Collector nor a Streamer", r.name)
	}
}

func (c *Controller) runCollector(ctx context.Context, r *runner, gen int, m Collector) {
	ticker := time.NewTicker(r.every)
	defer ticker.Stop()

	// Log the first failure and the first success after it; repeats of the
	// same failure go to debug so a missing tool does not flood the log.
	var lastErr string
	for {
		metrics, err := m.Collect(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if msg := err.Error(); msg != lastErr {
				c.log.Warnf("performance: %s: %s", r.name, msg)
				lastErr = msg
			} else {
				c.log.Debugf("performance: %s: %s", r.name, msg)
			}
			c.clear(r, gen)
		} else {
			if lastErr != "" {
				c.log.Infof("performance: %s: reading again", r.name)
				lastErr = ""
			}
			c.report(r, gen, metrics)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Controller) runStreamer(ctx context.Context, r *runner, gen int, m Streamer) {
	delay := streamRestartDelay
	var lastErr string
	for {
		// A tool can stay alive after it stops producing readings. Cancel
		// just this attempt once it is stale, including before its first
		// reading, and let the usual retry loop handle the failure.
		streamCtx, cancel := context.WithCancel(ctx)
		timeout := staleAfter * r.every
		timer := time.AfterFunc(timeout, cancel)
		received := false
		err := m.Stream(streamCtx, r.every, func(metrics []Metric) {
			if streamCtx.Err() != nil {
				return
			}
			timer.Reset(timeout)
			received = true
			c.report(r, gen, metrics)
		})
		if !timer.Stop() {
			err = fmt.Errorf("no readings for %s", timeout)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		c.clear(r, gen)

		if received {
			delay = streamRestartDelay
			lastErr = ""
		}
		if err == nil {
			err = errors.New("stream ended")
		}
		// repeats of the same failure, e.g. a missing tool, go to debug
		if msg := err.Error(); msg != lastErr {
			c.log.Warnf("performance: %s stopped: %s - restarting in %s", r.name, msg, delay)
			lastErr = msg
		} else {
			c.log.Debugf("performance: %s stopped: %s - restarting in %s", r.name, msg, delay)
		}
		if !c.wait(ctx, delay) {
			return
		}
		delay = min(delay*2, streamRestartMaxDelay)
	}
}

// backfillLocked fills an empty history with readings from monitors that
// implement Backfiller. c.mu must be held.
func (c *Controller) backfillLocked(now time.Time) {
	if len(c.history.Slice()) > 0 {
		return
	}
	var ticks [][]Metric
	for _, r := range c.runners {
		b, ok := r.mon.(Backfiller)
		if !ok {
			continue
		}
		readings := b.Backfill(now.Add(-historyWindow), now, c.conf.Every)
		for i, reading := range readings {
			if i >= len(ticks) {
				ticks = append(ticks, nil)
			}
			for _, m := range reading {
				ticks[i] = append(ticks[i], stamp(m, r.name, now))
			}
		}
	}
	for _, tick := range ticks {
		if len(tick) > 0 {
			c.history.Push(tick)
		}
	}
	if len(ticks) > 0 {
		c.lastTick = now
	}
}

func (c *Controller) tickLoop(ctx context.Context, every time.Duration) {
	defer c.wg.Done()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.tick(now)
		}
	}
}

// tick stores the readings that arrived since the previous tick.
func (c *Controller) tick(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// A late tick can see readings stamped after its scheduled time, so the
	// watermark moves past the newest one stored or the next tick would
	// store them again. report stamps later readings after the watermark.
	mark := now
	var fresh []Metric
	for _, m := range c.mergeLocked(now) {
		if m.Time().After(c.lastTick) {
			fresh = append(fresh, m)
			if m.Time().After(mark) {
				mark = m.Time()
			}
		}
	}
	if len(fresh) > 0 {
		c.history.Push(fresh)
	}
	c.lastTick = mark

	if c.prune.auto {
		c.pruneTickLocked(now)
	}
}

// mergeLocked merges the current readings of all monitors. A later monitor's
// metric replaces an earlier monitor's metric with the same device and name,
// except for auto detected monitors, where later monitors only add metrics
// the earlier ones do not report. Metrics keep the order in which they were
// first seen. c.mu must be held.
func (c *Controller) mergeLocked(now time.Time) []Metric {
	firstWins := c.prune.auto
	index := make(map[metricKey]int)
	var out []Metric
	for _, r := range c.runners {
		if !r.fresh(now) {
			continue
		}
		for _, m := range r.latest {
			k := keyOf(m)
			if i, ok := index[k]; ok {
				if !firstWins {
					out[i] = m
				}
			} else {
				index[k] = len(out)
				out = append(out, m)
			}
		}
	}
	return out
}

// fresh reports whether r has a reading that is not stale.
func (r *runner) fresh(now time.Time) bool {
	return !r.reportedAt.IsZero() && now.Sub(r.reportedAt) <= staleAfter*r.every
}

// waitOrDone waits d and returns true, or returns false as soon as ctx is
// done.
func waitOrDone(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func monitorNames(monitors []config.MonitorConfig) string {
	if len(monitors) == 0 {
		return "none"
	}
	names := make([]string, len(monitors))
	for i, m := range monitors {
		names[i] = m.Use
	}
	return strings.Join(names, ", ")
}
