package modelmanager

import (
	"fmt"
	"math"

	"github.com/mostlygeek/llama-swap/internal/config"
)

const gpuGiBMiB = int64(1024)

func capacityPoolScale(cfg config.Config, pool, uuid string, devices []detectedGPU, explicitUnit string) (int64, error) {
	if cfg.Routing.Router.Settings.Capacity == nil {
		return 0, fmt.Errorf("capacity router has no pools; set pool %q capacity explicitly", pool)
	}
	total := cfg.Routing.Router.Settings.Capacity.Pools[pool]
	if total <= 0 {
		return 0, fmt.Errorf("capacity pool %q has no positive total; set its capacity explicitly", pool)
	}
	var vram int64
	for _, device := range devices {
		if normalizedGPUUUID(device.UUID) == normalizedGPUUUID(uuid) {
			vram = device.VRAMMiB
			break
		}
	}
	if vram <= 0 {
		return 0, fmt.Errorf("cannot determine VRAM for GPU %q; set pool %q capacity explicitly", uuid, pool)
	}
	mibError := math.Abs(float64(total-vram)) / float64(vram)
	gibTotal := (vram + gpuGiBMiB - 1) / gpuGiBMiB
	gibError := math.Abs(float64(total-gibTotal)) / float64(gibTotal)
	const tolerance = 0.10
	switch {
	case mibError <= tolerance && mibError <= gibError:
		return 1, nil
	case gibError <= tolerance:
		return gpuGiBMiB, nil
	default:
		switch explicitUnit {
		case "MiB":
			return 1, nil
		case "GiB":
			return gpuGiBMiB, nil
		case "":
			return 0, fmt.Errorf("capacity pool %q total %d matches neither GPU %q VRAM in MiB (%d) nor GiB (%d); choose the pool unit explicitly", pool, total, uuid, vram, gibTotal)
		default:
			return 0, fmt.Errorf("capacity pool %q unit %q is invalid; choose MiB or GiB", pool, explicitUnit)
		}
	}
}

// capacityPoolUnits converts an internal MiB estimate into the configured
// unit for a pool. GiB pools round up so the estimate is never understated.
func capacityPoolUnits(mib, scale int64) (int64, error) {
	if mib < 0 || scale <= 0 {
		return 0, fmt.Errorf("invalid pool capacity conversion: %d MiB at scale %d", mib, scale)
	}
	if scale == 1 {
		return mib, nil
	}
	if mib > math.MaxInt64-(scale-1) {
		return 0, fmt.Errorf("capacity %d MiB overflows pool units at scale %d", mib, scale)
	}
	return (mib + scale - 1) / scale, nil
}

func validateGPUCapacityFits(id, uuid, pool string, usageMiB, vramMiB, poolTotal, scale int64) error {
	if usageMiB > vramMiB {
		return fmt.Errorf("copy %q needs %d MiB but GPU %s has %d MiB VRAM", id, usageMiB, uuid, vramMiB)
	}
	if scale <= 0 || usageMiB > poolTotal*scale {
		return fmt.Errorf("copy %q needs %d MiB but pool %q provides %d MiB", id, usageMiB, pool, poolTotal*scale)
	}
	return nil
}
