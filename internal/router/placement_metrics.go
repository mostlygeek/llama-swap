package router

import (
	"context"
	"slices"

	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
)

// MetricSnapshot is the narrow part of perf.Controller that placement uses:
// the latest merged metrics. Snapshot must be in-memory and non-blocking; it
// runs on the scheduler's serialized event loop.
type MetricSnapshot interface {
	Snapshot(ctx context.Context) ([]perf.Metric, error)
}

// placementGPUsWithMetrics wraps a GPU snapshot callback so every call merges
// the latest utilization sample of each GPU, matched by full GPU UUID. The
// callback's result is cloned before its Utilization is set, so the base
// snapshot is never mutated. UUID order, rank, capacity, margin, active flags
// and the statically configured external memory are preserved: memory.used is
// not external pressure. A nil source, a GPU without a sample, and a disabled
// or failing source leave the base snapshot unchanged.
func placementGPUsWithMetrics(base func() []scheduler.GPU, metrics MetricSnapshot) func() []scheduler.GPU {
	return func() []scheduler.GPU {
		gpus := slices.Clone(base())
		if metrics == nil {
			return gpus
		}
		snapshot, err := metrics.Snapshot(context.Background())
		if err != nil {
			return gpus
		}
		utilization := perf.GPUUtilizationByUUID(snapshot)
		for i := range gpus {
			sample, ok := utilization[gpus[i].UUID]
			if !ok {
				continue
			}
			gpus[i].Utilization = scheduler.Utilization{
				Percent:   sample.Percent,
				SampledAt: sample.SampledAt,
				Valid:     true,
			}
		}
		return gpus
	}
}
