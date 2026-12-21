package monitor

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
)

// testdata-smi scenarios. See config.TestdataSmiSettings.
const (
	TestdataIdle   = "idle"
	TestdataSingle = "single"
	TestdataSplit  = "split"
	TestdataMixed  = "mixed"
)

// Timing of the simulated workload. A model stays loaded or unloaded for a
// session, and each request slot may hold one request.
const (
	testdataSession = 10 * time.Minute
	testdataSlot    = 30 * time.Second
	testdataPrefill = 4 * time.Second
)

// Power and thermal model of a simulated GPU.
const (
	testdataTDP         = 350.0 // watts at full load
	testdataIdlePower   = 22.0  // watts with nothing loaded
	testdataLoadedPower = 38.0  // watts with a model loaded but no request
	testdataAmbient     = 32.0  // celsius
	testdataHeat        = 0.13  // celsius above ambient per watt, at steady state
	testdataThermalTau  = 40.0  // seconds for temperature to settle 63%
	testdataBaseVRAM    = 0.35  // GiB used with nothing loaded
	testdataMaxGPUs     = 16
)

var testdataGPUMetrics = []string{
	perf.MetricGPUUtil,
	perf.MetricGPUMemUsed,
	perf.MetricGPUMemTotal,
	perf.MetricGPUTemp,
	perf.MetricGPUMemTemp,
	perf.MetricGPUFan,
	perf.MetricGPUPower,
	perf.MetricGPUPowerLimit,
}

// TestdataSmi simulates GPUs running inference, for developing and testing
// the Performance page without GPU hardware. Every GPU metric llama-swap
// knows is generated unless omitted in its settings.
//
// The workload is a function of the wall clock and the seed, so restarts
// continue the same pattern, and it implements perf.Backfiller so the history
// is full from the start. Only temperature is stateful: it lags power draw.
type TestdataSmi struct {
	schedule

	gpus     int
	name     string
	vram     float64 // GiB per GPU
	scenario string
	omit     map[string]bool
	backfill bool
	seed     uint64

	mu    sync.Mutex
	temps []float64 // core temperature per GPU
	last  time.Time // time of the last reading
}

var (
	_ perf.Collector  = (*TestdataSmi)(nil)
	_ perf.Backfiller = (*TestdataSmi)(nil)
)

func NewTestdataSmi(s config.TestdataSmiSettings) (*TestdataSmi, error) {
	t := &TestdataSmi{
		gpus:     s.GPUs,
		name:     s.Name,
		vram:     s.VRAM,
		scenario: s.Scenario,
		omit:     make(map[string]bool),
		backfill: s.Backfill == nil || *s.Backfill,
		seed:     uint64(s.Seed), // #nosec G115 -- simulated values from fixed testdata constants
	}
	if t.gpus == 0 {
		t.gpus = 1
	}
	if t.gpus < 0 || t.gpus > testdataMaxGPUs {
		return nil, fmt.Errorf("testdata-smi: gpus must be between 1 and %d, got %d", testdataMaxGPUs, t.gpus)
	}
	if t.name == "" {
		t.name = "Testdata GPU"
	}
	if t.vram == 0 {
		t.vram = 24
	}
	if t.vram < 1 {
		return nil, fmt.Errorf("testdata-smi: vramGiB must be at least 1, got %v", t.vram)
	}
	switch t.scenario {
	case "":
		t.scenario = TestdataSingle
	case TestdataIdle, TestdataSingle, TestdataSplit, TestdataMixed:
	default:
		return nil, fmt.Errorf("testdata-smi: unknown scenario %q, valid scenarios are: %s", t.scenario,
			strings.Join([]string{TestdataIdle, TestdataSingle, TestdataSplit, TestdataMixed}, ", "))
	}
	for _, name := range s.Omit {
		if !isTestdataMetric(name) {
			return nil, fmt.Errorf("testdata-smi: cannot omit %q, valid metrics are: %s", name,
				strings.Join(testdataGPUMetrics, ", "))
		}
		t.omit[name] = true
	}
	return t, nil
}

func isTestdataMetric(name string) bool {
	for _, m := range testdataGPUMetrics {
		if m == name {
			return true
		}
	}
	return false
}

func (t *TestdataSmi) Name() string { return config.MonitorTestdataSmi }

func (t *TestdataSmi) Collect(ctx context.Context) ([]perf.Metric, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.step(time.Now(), false), nil
}

// Backfill returns readings for each interval between from and to, oldest
// first, so the history is not empty when llama-swap starts. It returns nil
// when backfill is turned off.
func (t *TestdataSmi) Backfill(from, to time.Time, every time.Duration) [][]perf.Metric {
	if !t.backfill || every <= 0 {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var out [][]perf.Metric
	for ts := from; ts.Before(to); ts = ts.Add(every) {
		out = append(out, t.step(ts, true))
	}
	return out
}

// step simulates every GPU at now. stamped sets the metrics' time to now,
// which backfilled readings need.
func (t *TestdataSmi) step(now time.Time, stamped bool) []perf.Metric {
	dt := now.Sub(t.last).Seconds()
	if t.temps == nil || dt <= 0 || dt > 10*testdataThermalTau {
		dt = math.Inf(1) // settle instantly
		t.temps = make([]float64, t.gpus)
	}
	t.last = now

	var out []perf.Metric
	for i := 0; i < t.gpus; i++ {
		w := t.workload(i, now)

		power := testdataIdlePower
		util := 0.0
		vram := testdataBaseVRAM
		if w.loaded {
			power = testdataLoadedPower
			vram += w.modelGiB
		}
		if w.active {
			util = w.util
			power += (testdataTDP - testdataLoadedPower) * w.util / 100
			vram += w.kvGiB
		}
		// small wobble so idle lines are not perfectly flat
		util = clamp(util+2*t.noise(i, now, 1), 0, 100)
		power = math.Max(power+3*t.noise(i, now, 2), 5)
		vram = math.Min(vram, t.vram)

		target := testdataAmbient + testdataHeat*power
		t.temps[i] += (target - t.temps[i]) * (1 - math.Exp(-dt/testdataThermalTau))
		temp := t.temps[i]
		fan := clamp(30+(temp-50)*2.2, 30, 100)

		g := newGPUMetrics(perf.Device{
			ID:    perf.GPUDeviceID(config.MonitorTestdataSmi, fmt.Sprintf("00ff:%02x:00.0", i+1), "", i),
			Index: i,
			Name:  t.name,
		})
		add := func(name string, v float64, unit perf.Unit) {
			if t.omit[name] {
				return
			}
			if stamped {
				g.out = append(g.out, perf.NewMetricAt(name, g.device, v, unit, now))
			} else {
				g.add(name, v, true, unit)
			}
		}
		add(perf.MetricGPUUtil, round1(util), perf.UnitPercent)
		total := t.vram * 1024 * mib
		add(perf.MetricGPUMemUsed, min(math.Round(vram*1024)*mib, total), perf.UnitBytes)
		add(perf.MetricGPUMemTotal, total, perf.UnitBytes)
		add(perf.MetricGPUTemp, round1(temp), perf.UnitCelsius)
		add(perf.MetricGPUMemTemp, round1(temp+6+0.02*power), perf.UnitCelsius)
		add(perf.MetricGPUFan, round1(fan), perf.UnitPercent)
		add(perf.MetricGPUPower, round1(power), perf.UnitWatts)
		add(perf.MetricGPUPowerLimit, testdataTDP, perf.UnitWatts)
		out = append(out, g.out...)
	}
	return out
}

// testdataWork is what one GPU is doing at an instant.
type testdataWork struct {
	loaded   bool
	modelGiB float64
	active   bool
	util     float64 // percent, while active
	kvGiB    float64 // KV cache, while active
}

// workload decides what GPU i is doing at now from the scenario.
//
//   - idle: nothing is loaded.
//   - single: a model on GPU 0 only.
//   - split: one model split across all GPUs, which work on the same
//     requests. GPU 0 also holds the output layers so it is a little busier.
//   - mixed: a different model on each GPU, each with its own requests.
func (t *TestdataSmi) workload(i int, now time.Time) testdataWork {
	var stream uint64 // which GPUs share a model and requests
	modelGiB := 0.0
	switch t.scenario {
	case TestdataIdle:
		return testdataWork{}
	case TestdataSingle:
		if i != 0 {
			return testdataWork{}
		}
		modelGiB = t.vram * 0.62
	case TestdataSplit:
		modelGiB = t.vram * 0.7
		if i == 0 {
			modelGiB += 1.2
		}
	case TestdataMixed:
		stream = uint64(i + 1) // #nosec G115 -- simulated values from fixed testdata constants
		modelGiB = t.vram * (0.3 + 0.5*t.hash(stream, 99, 0))
	}

	session := uint64(now.UnixNano() / int64(testdataSession))
	if t.hash(stream, 1, session) > 0.8 {
		return testdataWork{} // unloaded this session
	}
	w := testdataWork{loaded: true, modelGiB: modelGiB}

	slot := now.UnixNano() / int64(testdataSlot)
	if t.hash(stream, 2, uint64(slot)) > 0.55 {
		return w // no request in this slot
	}
	into := time.Duration(now.UnixNano() - slot*int64(testdataSlot))
	length := time.Duration((0.35 + 0.65*t.hash(stream, 3, uint64(slot))) * float64(testdataSlot))
	if into >= length {
		return w
	}

	w.active = true
	if into < testdataPrefill {
		w.util = 97
	} else {
		w.util = 62 + 25*t.hash(stream, 4, uint64(slot))
	}
	w.kvGiB = (0.4 + 1.6*t.hash(stream, 5, uint64(slot))) * float64(into) / float64(length)
	if t.scenario == TestdataSplit {
		w.util *= 0.86 + 0.04*float64(max(0, 3-i))/3
		w.kvGiB /= float64(t.gpus)
	}
	return w
}

// noise returns a deterministic value in [-1, 1) for GPU i at now.
func (t *TestdataSmi) noise(i int, now time.Time, kind uint64) float64 {
	return 2*t.hash(uint64(i+1), 100+kind, uint64(now.Unix())) - 1 // #nosec G115 -- simulated values from fixed testdata constants
}

// hash returns a deterministic value in [0, 1) for the seed and inputs,
// using the splitmix64 finalizer.
func (t *TestdataSmi) hash(a, b, c uint64) float64 {
	x := t.seed ^ a*0x9e3779b97f4a7c15 ^ b*0xbf58476d1ce4e5b9 ^ c*0x94d049bb133111eb
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return float64(x>>11) / (1 << 53)
}

func clamp(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

func round1(v float64) float64 { return math.Round(v*10) / 10 }
