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

func modelHasKey(raw []byte, id, key string) bool {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
		return false
	}
	models := child(doc.Content[0], "models")
	model := child(models, id)
	return model != nil && child(model, key) != nil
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
	lines := strings.SplitAfter(string(raw), "\n")
	newValue := "CUDA_VISIBLE_DEVICES=" + uuid
	if env != nil && env.Kind == yaml.SequenceNode {
		found := false
		for _, entry := range env.Content {
			if entry.Kind != yaml.ScalarNode || !strings.HasPrefix(entry.Value, "CUDA_VISIBLE_DEVICES=") {
				continue
			}
			index := entry.Line - 1
			if index < 0 || index >= len(lines) || !strings.Contains(lines[index], entry.Value) {
				return nil, fmt.Errorf("cannot locate CUDA_VISIBLE_DEVICES line for model %s", id)
			}
			lines[index] = strings.Replace(lines[index], entry.Value, newValue, 1)
			found = true
		}
		if found {
			return []byte(strings.Join(lines, "")), nil
		}
		if env.Style&yaml.FlowStyle != 0 {
			index := env.Line - 1
			if index < 0 || index >= len(lines) {
				return nil, fmt.Errorf("cannot locate env line for model %s", id)
			}
			line := lines[index]
			close := strings.LastIndex(line, "]")
			if close < 0 {
				return nil, fmt.Errorf("cannot locate env sequence end for model %s", id)
			}
			sep := ""
			if len(env.Content) > 0 {
				sep = ", "
			}
			lines[index] = line[:close] + sep + newValue + line[close:]
			return []byte(strings.Join(lines, "")), nil
		}
		indent := "      "
		at := env.Line
		if len(env.Content) > 0 {
			last := env.Content[len(env.Content)-1]
			at = last.Line
			if at-1 >= 0 && at-1 < len(lines) {
				indent = lines[at-1][:len(lines[at-1])-len(strings.TrimLeft(lines[at-1], " "))]
			}
		}
		lines = insertTextLine(lines, at, indent+"- "+newValue+"\n")
		return []byte(strings.Join(lines, "")), nil
	}
	if env == nil {
		at := model.Line
		indent := "    "
		if len(model.Content) > 0 {
			key := model.Content[0]
			if key.Line-1 >= 0 && key.Line-1 < len(lines) {
				line := lines[key.Line-1]
				indent = line[:len(line)-len(strings.TrimLeft(line, " "))]
			}
		}
		lines = insertTextLine(lines, at, indent+"env: ["+newValue+"]\n")
		return []byte(strings.Join(lines, "")), nil
	}
	if env.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("model %q env must be a sequence", id)
	}
	return nil, fmt.Errorf("cannot add CUDA_VISIBLE_DEVICES to model %s env", id)
}

func insertTextLine(lines []string, line int, value string) []string {
	if line < 0 {
		line = 0
	}
	if line > len(lines) {
		line = len(lines)
	}
	lines = append(lines, "")
	copy(lines[line+1:], lines[line:])
	lines[line] = value
	return lines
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
