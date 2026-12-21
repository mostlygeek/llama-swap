package perf

import (
	"maps"
	"slices"
	"strings"
	"time"
)

// Auto detection often finds several tools that report the same GPUs, e.g.
// sysfs, rocm-smi and lactd. Auto detected monitors are listed in order of
// preference and a later monitor only adds metrics the earlier ones do not
// report, so a monitor that adds nothing is run for nothing. The Controller
// learns which ones are needed:
//
//  1. All of them run for learnRounds ticks while it records what each one
//     reports, per device and metric.
//  2. Walking from the first (preferred) monitor to the last, it keeps a
//     monitor only if it reports something no monitor kept so far does. The
//     rest are pruned: stopped until the next round of learning.
//  3. It learns again when the set of GPUs the kept monitors report changes,
//     e.g. an external GPU was plugged in or a kept monitor started failing,
//     and every relearnEvery in case a pruned monitor would now see a GPU
//     the kept ones do not.
//
// Monitors listed in performance.monitors are never pruned.
const (
	learnRounds  = 3
	relearnEvery = 10 * time.Minute
)

// pruneState is the Controller's learning state. It is guarded by
// Controller.mu.
type pruneState struct {
	auto      bool // the monitors were auto detected
	learning  bool
	learnedAt time.Time
	gpus      map[string]struct{} // GPU device IDs seen while learning
}

// MonitorStatus describes one of the Controller's monitors.
type MonitorStatus struct {
	Name                string
	Every               time.Duration
	RequiresActiveModel bool
	Running             bool
	// Pruned is true when the auto detected monitor was stopped because
	// the monitors before it report everything it does.
	Pruned bool
}

// Monitors returns the status of the running monitors, in merge order, and
// whether the Controller is still learning which auto detected monitors to
// keep.
func (c *Controller) Monitors() (monitors []MonitorStatus, learning bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.runners {
		monitors = append(monitors, MonitorStatus{
			Name:                r.name,
			Every:               r.every,
			RequiresActiveModel: r.requireActive,
			Running:             r.cancel != nil,
			Pruned:              r.pruned,
		})
	}
	return monitors, c.prune.learning
}

// startLearningLocked starts a round of learning, restarting pruned
// monitors. c.mu must be held.
func (c *Controller) startLearningLocked() {
	c.prune.learning = true
	c.prune.gpus = make(map[string]struct{})
	for _, r := range c.runners {
		r.seen = make(map[metricKey]struct{})
		r.rounds = 0
		if r.pruned {
			r.pruned = false
			if c.runCtx != nil && c.shouldRun(r) {
				c.startRunner(c.runCtx, r)
			}
		}
	}
}

// pruneTickLocked records the monitors' readings while learning, prunes once
// every monitor ran for learnRounds ticks, and starts learning again when
// needed. c.mu must be held.
func (c *Controller) pruneTickLocked(now time.Time) {
	if !c.prune.learning {
		if reason := c.relearnReasonLocked(now); reason != "" {
			c.log.Infof("performance: %s, checking which monitors are needed", reason)
			c.startLearningLocked()
		}
		return
	}

	ready := true
	for _, r := range c.runners {
		// a monitor waiting for an active model or for its first reading
		// has nothing to show yet
		if r.cancel == nil || !r.attempted {
			ready = false
			continue
		}
		if r.fresh(now) {
			for _, m := range r.latest {
				r.seen[keyOf(m)] = struct{}{}
				if d := m.Device(); d.Kind == DeviceGPU {
					c.prune.gpus[d.ID] = struct{}{}
				}
			}
		}
		r.rounds++
		if r.rounds < learnRounds {
			ready = false
		}
	}
	if ready {
		c.pruneLocked(now)
	}
}

// pruneLocked stops the monitors whose metrics are all reported by monitors
// listed before them. c.mu must be held.
func (c *Controller) pruneLocked(now time.Time) {
	keptBy := make(map[metricKey]string)
	var kept []string
	for _, r := range c.runners {
		coveredBy := make(map[string]struct{})
		needed := false
		for k := range r.seen {
			if name, ok := keptBy[k]; ok {
				coveredBy[name] = struct{}{}
			} else {
				needed = true
			}
		}
		if needed {
			for k := range r.seen {
				if _, ok := keptBy[k]; !ok {
					keptBy[k] = r.name
				}
			}
			kept = append(kept, r.name)
			continue
		}

		r.pruned = true
		c.stopRunner(r)
		if len(coveredBy) == 0 {
			c.log.Infof("performance: pruned %s: it reported nothing", r.name)
		} else {
			c.log.Infof("performance: pruned %s: everything it reports comes from %s",
				r.name, strings.Join(slices.Sorted(maps.Keys(coveredBy)), ", "))
		}
	}
	c.log.Infof("performance: running monitors: %s", strings.Join(kept, ", "))
	c.prune.learning = false
	c.prune.learnedAt = now
}

// relearnReasonLocked returns why learning should start again, or "" when it
// should not. c.mu must be held.
func (c *Controller) relearnReasonLocked(now time.Time) string {
	if now.Sub(c.prune.learnedAt) >= relearnEvery {
		return "periodic check"
	}

	// GPUs come and go while kept monitors wait for an active model
	current := make(map[string]struct{})
	for _, r := range c.runners {
		if r.pruned {
			continue
		}
		if r.cancel == nil {
			return ""
		}
		if !r.fresh(now) {
			continue
		}
		for _, m := range r.latest {
			if d := m.Device(); d.Kind == DeviceGPU {
				current[d.ID] = struct{}{}
			}
		}
	}
	for id := range current {
		if _, ok := c.prune.gpus[id]; !ok {
			return "new GPU " + id
		}
	}
	for id := range c.prune.gpus {
		if _, ok := current[id]; !ok {
			return "GPU " + id + " is no longer reported"
		}
	}
	return ""
}
