package modelmanager

import (
	"fmt"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func normalizedGPUUUID(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

func (m *Manager) planGPUModels(cfg config.Config, req RegisterRequest, model string, ctx int, kv string, projectorBytes int64, cmd string) ([]GPUModelPlan, error) {
	devices := m.detected().GPUs
	slices.SortFunc(devices, func(a, b detectedGPU) int { return a.Index - b.Index })
	if len(devices) == 0 {
		return nil, fmt.Errorf("no GPUs with stable UUIDs were detected")
	}
	found := false
	for _, device := range devices {
		if normalizedGPUUUID(device.UUID) == normalizedGPUUUID(req.GPU) {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("GPU %q is not detected", req.GPU)
	}
	devices = slices.DeleteFunc(devices, func(device detectedGPU) bool { return normalizedGPUUUID(device.UUID) != normalizedGPUUUID(req.GPU) })
	capacityRouter := cfg.Routing.Router.Use == "capacity" && cfg.Routing.Router.Settings.Capacity != nil && len(cfg.Routing.Router.Settings.Capacity.Pools) > 0
	parts, _, err := localHeaders(model)
	if err != nil {
		return nil, fmt.Errorf("cannot estimate model for GPU registration: %w", err)
	}
	e, err := estimate(parts, projectorBytes, ctx, kv, 0, 0, cmd)
	if err != nil {
		return nil, err
	}
	usage := toMiB(e.VRAMGiB)
	out := make([]GPUModelPlan, 0, 1)
	for _, device := range devices {
		id := req.Name
		if _, exists := cfg.Models[id]; exists {
			return nil, fmt.Errorf("generated model name %q already exists", id)
		}
		if real, found := cfg.RealModelName(id); found {
			return nil, fmt.Errorf("generated model name %q is already an alias of %q", id, real)
		}
		if _, found := cfg.Selectors[id]; found {
			return nil, fmt.Errorf("generated model name %q is already a selector", id)
		}
		pool := strings.TrimSpace(req.GPUPools[device.UUID])
		if pool == "" {
			pool = inferPoolForGPU(cfg, device.UUID)
		}
		if pool != "" && (!capacityRouter || cfg.Routing.Router.Settings.Capacity.Pools[pool] == 0) {
			return nil, fmt.Errorf("pool %q is not configured in routing.router.settings.capacity.pools", pool)
		}
		capacity := usage
		poolScale := int64(1)
		if pool != "" {
			poolScale, err = capacityPoolScale(cfg, pool, device.UUID, m.detected().GPUs, req.GPUPoolUnits[device.UUID])
			if err != nil {
				return nil, err
			}
		}

		if pool != "" {
			if err := validateGPUCapacityFits(id, device.UUID, pool, capacity, device.VRAMMiB, cfg.Routing.Router.Settings.Capacity.Pools[pool], poolScale); err != nil {
				return nil, err
			}
		} else if err := validateGPUCapacityFits(id, device.UUID, "(unpooled)", capacity, device.VRAMMiB, capacity, 1); err != nil {
			return nil, err
		}
		out = append(out, GPUModelPlan{ID: id, UUID: device.UUID, Pool: pool, CapacityMiB: capacity, Fits: capacity <= device.VRAMMiB, PoolScale: poolScale})
	}
	return out, nil
}

func inferPoolForGPU(cfg config.Config, uuid string) string {
	var found string
	for _, model := range cfg.Models {
		assigned := ""
		for _, entry := range model.Env {
			key, value, ok := strings.Cut(entry, "=")
			if ok && key == "CUDA_VISIBLE_DEVICES" {
				assigned = value
			}
		}
		if normalizedGPUUUID(assigned) != normalizedGPUUUID(uuid) || len(model.Capacities) != 1 {
			continue
		}
		for pool := range model.Capacities {
			if found != "" && found != pool {
				return ""
			}
			found = pool
		}
	}
	if found == "" && cfg.Routing.Router.Settings.Capacity != nil && len(cfg.Routing.Router.Settings.Capacity.Pools) == 1 {
		for pool := range cfg.Routing.Router.Settings.Capacity.Pools {
			return pool
		}
	}
	return found
}
