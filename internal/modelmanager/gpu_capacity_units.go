package modelmanager

import (
	"fmt"
	"math"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

const gpuGiBMiB = int64(1024)

type gpuPoolScale struct {
	pool  string
	scale int64 // source pool units to canonical MiB
}

func capacityPoolScale(cfg config.Config, pool, uuid string, devices []detectedGPU) (int64, error) {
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
		return 0, fmt.Errorf("capacity pool %q total %d matches neither GPU %q VRAM in MiB (%d) nor GiB (%d); set the pool capacity explicitly", pool, total, uuid, vram, gibTotal)
	}
}

func modelGPUUUID(model config.ModelConfig) string {
	for _, item := range model.Env {
		key, value, ok := strings.Cut(item, "=")
		if ok && key == "CUDA_VISIBLE_DEVICES" {
			return value
		}
	}
	return ""
}

// normalizeGPUCapacityPools converts selected pool totals and all configured
// usages in those pools into the manager's canonical MiB representation.
func normalizeGPUCapacityPools(raw []byte, cfg config.Config, scales map[string]int64) ([]byte, error) {
	if len(scales) == 0 {
		return raw, nil
	}
	pools := map[string]int64{}
	for pool, scale := range scales {
		if scale <= 0 {
			return nil, fmt.Errorf("invalid unit scale for pool %q", pool)
		}
		total := cfg.Routing.Router.Settings.Capacity.Pools[pool]
		if total > math.MaxInt64/scale {
			return nil, fmt.Errorf("capacity pool %q is too large to normalize", pool)
		}
		pools[pool] = total * scale
	}
	models := map[string]map[string]int64{}
	for id, model := range cfg.Models {
		for pool, scale := range scales {
			if usage, ok := model.Capacities[pool]; ok {
				if usage > math.MaxInt64/scale {
					return nil, fmt.Errorf("model %q capacity for pool %q is too large", id, pool)
				}
				if models[id] == nil {
					models[id] = map[string]int64{}
				}
				models[id][pool] = usage * scale
			}
		}
		if models[id] != nil {
			models[id]["evictCost"] = model.EvictCost
		}
	}
	return setRouting(raw, routingRequest{Pools: pools, Models: models})
}

// replaceModelGPUEnv changes only CUDA_VISIBLE_DEVICES, retaining other env
// entries and their YAML comments.
func replaceModelGPUEnv(raw []byte, id, uuid string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, fmt.Errorf("cannot parse config while setting GPU for %s", id)
	}
	models := child(doc.Content[0], "models")
	model := child(models, id)
	if model == nil {
		return nil, fmt.Errorf("model %q missing while setting GPU", id)
	}
	env := child(model, "env")
	if env == nil {
		env = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		setKey(model, "env", env)
	}
	if env.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("model %q env must be a sequence", id)
	}
	found := false
	for _, entry := range env.Content {
		key, _, ok := strings.Cut(entry.Value, "=")
		if entry.Kind == yaml.ScalarNode && ok && key == "CUDA_VISIBLE_DEVICES" {
			entry.Value = "CUDA_VISIBLE_DEVICES=" + uuid
			entry.Tag = "!!str"
			found = true
		}
	}
	if !found {
		env.Content = append(env.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "CUDA_VISIBLE_DEVICES=" + uuid})
	}
	var out strings.Builder
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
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
