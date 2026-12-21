package router

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

const driverTestGPU = "GPU-11111111-1111-1111-1111-111111111111"

func TestPlacementDriver_UsesDriverCapacityAndSubtractsOwnMemory(t *testing.T) {
	base := func() []scheduler.GPU {
		return []scheduler.GPU{{UUID: driverTestGPU, Capacity: 24576 * (1 << 20), AutoCapacity: true}}
	}
	query := func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{{UUID: driverTestGPU, TotalMiB: 24576, ReservedMiB: 512, UsedMiB: 12000, SampledAt: time.Now(), Processes: []hw.NvidiaPlacementProcess{{PID: 71, UsedMiB: 5000}, {PID: 92, UsedMiB: 3000}}}}, nil
	}
	got := placementGPUsWithDriver(base, query, func() map[int]string { return map[int]string{71: "m"} }, nil)()[0]
	require.Equal(t, int64(24064)*(1<<20), got.Capacity)
	require.Equal(t, int64(7000)*(1<<20), got.External)
	require.True(t, got.MemoryFresh)
	require.False(t, got.Offline)
}

func TestPlacementDriver_BlocksFailedOrMissingGPUAndRecovers(t *testing.T) {
	base := func() []scheduler.GPU { return []scheduler.GPU{{UUID: driverTestGPU, Capacity: 24000 * (1 << 20)}} }
	failed := true
	query := func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error) {
		if failed {
			return nil, errors.New("Xid 79")
		}
		return []hw.NvidiaPlacementGPU{{UUID: driverTestGPU, TotalMiB: 24576, UsedMiB: 1000, SampledAt: time.Now()}}, nil
	}
	snapshot := placementGPUsWithDriver(base, query, func() map[int]string { return map[int]string{} }, nil)
	first := snapshot()[0]
	require.True(t, first.Offline)
	require.Contains(t, first.UnavailableReason, "Xid 79")
	failed = false
	recovered := snapshot()[0]
	require.False(t, recovered.Offline)
	require.True(t, recovered.MemoryFresh)
	require.Empty(t, recovered.UnavailableReason)
}

func TestPlacementDriver_RejectsStaleMemorySample(t *testing.T) {
	base := func() []scheduler.GPU { return []scheduler.GPU{{UUID: driverTestGPU, Capacity: 24000 * (1 << 20)}} }
	query := func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{{UUID: driverTestGPU, TotalMiB: 24576, UsedMiB: 0, SampledAt: time.Now().Add(-time.Minute)}}, nil
	}
	got := placementGPUsWithDriver(base, query, func() map[int]string { return nil }, nil)()[0]
	require.True(t, got.Offline)
	require.False(t, got.MemoryFresh)
	require.Equal(t, "driver memory sample is stale", got.UnavailableReason)
}

func TestPlacementDriver_LostCardDoesNotHideHealthySibling(t *testing.T) {
	other := "GPU-22222222-2222-2222-2222-222222222222"
	base := func() []scheduler.GPU {
		return []scheduler.GPU{{UUID: driverTestGPU, Capacity: 24000 * (1 << 20)}, {UUID: other, Capacity: 24000 * (1 << 20)}}
	}
	query := func(context.Context, []string) ([]hw.NvidiaPlacementGPU, error) {
		return []hw.NvidiaPlacementGPU{
			{UUID: driverTestGPU, Err: "Xid 79"},
			{UUID: other, TotalMiB: 24576, UsedMiB: 500, SampledAt: time.Now()},
		}, nil
	}
	got := placementGPUsWithDriver(base, query, func() map[int]string { return nil }, nil)()
	require.True(t, got[0].Offline)
	require.Contains(t, got[0].UnavailableReason, "Xid 79")
	require.False(t, got[1].Offline)
	require.True(t, got[1].MemoryFresh)
}

func TestPlacementSlots_UsesLlamaParallelFlag(t *testing.T) {
	require.Equal(t, 2, placementSlots(config.ModelConfig{Cmd: "llama-server -np 2", ConcurrencyLimit: 10}))
	require.Equal(t, 3, placementSlots(config.ModelConfig{Cmd: "llama-server --parallel=3", ConcurrencyLimit: 10}))
}
