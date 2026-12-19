package router

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

// fakeMetricSource is a MetricSnapshot with fixed metrics. calls counts the
// snapshots taken, so a test can prove whether the scheduler sampled at all.
type fakeMetricSource struct {
	metrics []perf.Metric
	err     error
	calls   atomic.Int32
}

func (f *fakeMetricSource) Snapshot(context.Context) ([]perf.Metric, error) {
	f.calls.Add(1)
	return f.metrics, f.err
}

func utilMetric(uuid string, percent float64, at time.Time) perf.Metric {
	return perf.NewMetricAt(perf.MetricGPUUtil, perf.Device{
		Kind:       perf.DeviceGPU,
		ID:         "pci:0000:05:00.0",
		VendorUUID: uuid,
	}, percent, perf.UnitPercent, at)
}

func newPlacementCapacityWithMetrics(t *testing.T, conf config.Config, metrics MetricSnapshot) *Capacity {
	t.Helper()
	r, err := NewCapacityWithMetrics(conf, newPlacementLogs(t), metrics)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Shutdown(time.Second) })
	return r
}

func newPlacementUpstream(t *testing.T) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	return upstream.URL
}

func servePlacement(t *testing.T, r *Capacity) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code)
}

func TestPlacementGPUsWithMetrics_MergesByUUID(t *testing.T) {
	at := time.Now()
	base := func() []scheduler.GPU {
		return []scheduler.GPU{
			{UUID: testGPU0, Rank: 0, Capacity: 100, Margin: 1, External: 2, Active: true},
			{UUID: testGPU1, Rank: 1, Capacity: 200, Margin: 3, External: 4},
		}
	}
	source := &fakeMetricSource{metrics: []perf.Metric{utilMetric(testGPU0, 42.5, at)}}

	require.Equal(t, []scheduler.GPU{
		{
			UUID: testGPU0, Rank: 0, Capacity: 100, Margin: 1, External: 2, Active: true,
			Utilization: scheduler.Utilization{Percent: 42.5, SampledAt: at, Valid: true},
		},
		{UUID: testGPU1, Rank: 1, Capacity: 200, Margin: 3, External: 4},
	}, placementGPUsWithMetrics(base, source)())
	require.Equal(t, int32(1), source.calls.Load())
}

func TestPlacementGPUsWithMetrics_FreshCopy(t *testing.T) {
	at := time.Now()
	shared := []scheduler.GPU{{UUID: testGPU0, Capacity: 1 << 30}}
	source := &fakeMetricSource{metrics: []perf.Metric{utilMetric(testGPU0, 50, at)}}
	next := placementGPUsWithMetrics(func() []scheduler.GPU { return shared }, source)

	first := next()
	require.Equal(t, scheduler.Utilization{Percent: 50, SampledAt: at, Valid: true}, first[0].Utilization)
	first[0].UUID = "mutated"
	first[0].Utilization.Percent = 0

	require.Equal(t, testGPU0, shared[0].UUID, "the base snapshot must not be mutated")
	require.False(t, shared[0].Utilization.Valid)
	second := next()
	require.Equal(t, testGPU0, second[0].UUID)
	require.Equal(t, 50.0, second[0].Utilization.Percent)
}

func TestPlacementGPUsWithMetrics_FallbackUnchanged(t *testing.T) {
	base := func() []scheduler.GPU {
		return []scheduler.GPU{
			{UUID: testGPU0, Rank: 0, Capacity: 1 << 30, Margin: 1, External: 2},
			{UUID: testGPU1, Rank: 1, Capacity: 1 << 30, Margin: 3, External: 4},
		}
	}
	for name, source := range map[string]MetricSnapshot{
		"nil":      nil,
		"empty":    &fakeMetricSource{},
		"disabled": &fakeMetricSource{err: perf.ErrDisabled},
		"error":    &fakeMetricSource{err: errors.New("metrics unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, base(), placementGPUsWithMetrics(base, source)())
		})
	}
}

func TestRouterPlacementMetrics_T05LowerLoadOnGPU1(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}
	source := &fakeMetricSource{metrics: []perf.Metric{
		utilMetric(testGPU0, 90, time.Now()),
		utilMetric(testGPU1, 5, time.Now()),
	}}
	r := newPlacementCapacityWithMetrics(t, placementConf(f, newPlacementUpstream(t), model), source)

	servePlacement(t, r)

	require.Equal(t, []string{testGPU1}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))
	require.Positive(t, source.calls.Load())
}

func TestRouterPlacementMetrics_T17StaleFallsBackToRank(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}
	stale := time.Now().Add(-time.Minute)
	source := &fakeMetricSource{metrics: []perf.Metric{
		utilMetric(testGPU0, 90, stale),
		utilMetric(testGPU1, 0, stale),
	}}
	r := newPlacementCapacityWithMetrics(t, placementConf(f, newPlacementUpstream(t), model), source)

	servePlacement(t, r)

	// A stale sample is not comparable: the configured rank order wins.
	require.Equal(t, []string{testGPU0}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))
}

func TestRouterPlacementMetrics_DisabledFallsBackToRank(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}
	source := &fakeMetricSource{err: perf.ErrDisabled}
	r := newPlacementCapacityWithMetrics(t, placementConf(f, newPlacementUpstream(t), model), source)

	servePlacement(t, r)

	require.Equal(t, []string{testGPU0}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))
}

func TestRouterPlacementMetrics_LegacyConstructorDoesNotSample(t *testing.T) {
	f := newFakeLlamaServer(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000}}
	r := newPlacementCapacity(t, placementConf(f, newPlacementUpstream(t), model))

	servePlacement(t, r)

	// NewCapacity has no metrics source, so placement keeps rank order.
	require.Equal(t, []string{testGPU0}, fileEnvValues(t, f.envFile, "CUDA_VISIBLE_DEVICES"))
}
