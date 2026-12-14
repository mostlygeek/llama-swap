package modelmanager

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// Destination names come from a trusted launch template, never a request or GGUF metadata.
var deviceName = regexp.MustCompile("^(CUDA|ROCm|Vulkan|SYCL)[0-9]+$")

func (m *Manager) offloadTarget(cmd string, limit float64) (string, float64) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.hardware == nil || len(m.hardware.Accelerators) != 1 {
		return "", 0
	}
	a := m.hardware.Accelerators[0]
	if a.Kind != "gpu" || a.Memory.Kind != "dedicated" || a.Memory.CapacityBytes == nil {
		return "", 0
	}
	limit = min(limit, float64(*a.Memory.CapacityBytes)/gib)
	args, err := config.SanitizeCommand(cmd)
	if err != nil {
		return "", 0
	}
	device := ""
	for i, arg := range args {
		flag, value, has := strings.Cut(arg, "=")
		switch flag {
		case "--device", "-dev":
			if !has && i+1 < len(args) {
				value = args[i+1]
			}
			if !deviceName.MatchString(value) || device != "" {
				return "", 0
			}
			device = value
		case "--spec-type", "--model-draft", "-md", "--spec-draft-model", "--draft-model":
			// The GGUF estimate does not include draft weights and state.
			return "", 0
		case "--main-gpu", "-mg", "--tensor-split", "-ts", "--split-mode", "-sm", "--override-tensor", "-ot":
			return "", 0
		}
	}
	if device == "" && a.Vendor != nil && strings.EqualFold(*a.Vendor, "NVIDIA") {
		device = "CUDA0"
	}
	return device, limit
}

func supportsInput(device string, t ggufTensor) bool {
	if t.Ne0 <= 0 || t.Size <= 0 {
		return false
	}
	// With an explicitly selected non-CUDA backend, restrict automatic placement
	// to standard floating point embeddings. Quantized row support varies by backend.
	if !strings.HasPrefix(device, "CUDA") {
		return t.Type == 0 || t.Type == 1
	}
	switch t.Type {
	case 0, 1, 2, 3, 6, 7, 8, 10, 11, 12, 13, 14, 16, 17, 18, 19, 20, 21, 22, 23, 26, 29, 30, 39:
		return cudaGathers(t)
	}
	return false
}

// Re-estimate the exact flags used by registration. Empty policy preserves legacy API behavior.
func (m *Manager) proposePlacement(parts []*ggufHeader, proj int64, ctx int, kv string, vram, ram float64, cmd, policy string, reserve int) (*Estimate, []string, error) {
	if policy != "" && policy != "manual" && policy != "gpu" && policy != "balanced" {
		return nil, nil, fmt.Errorf("unknown placement policy")
	}
	if reserve < 0 || reserve > 100 {
		return nil, nil, fmt.Errorf("VRAM reserve must be between 0 and 100 percent")
	}
	base, err := estimate(parts, proj, ctx, kv, vram, ram, cmd)
	if err != nil || policy == "" || policy == "manual" {
		return base, nil, err
	}
	return m.moveInputs(base, parts, proj, ctx, kv, vram, ram, cmd, policy, reserve)
}

func (m *Manager) moveInputs(base *Estimate, parts []*ggufHeader, proj int64, ctx int, kv string, vram, ram float64, cmd, policy string, reserve int) (*Estimate, []string, error) {
	device, limit := m.offloadTarget(cmd, vram)
	pl := parsePlacement(cmd)
	if device == "" || limit <= 0 || pl.ngl == 0 || len(pl.overrides) > 0 || base.Layers == 0 || base.KVGiB == 0 {
		base.Reasons = append(base.Reasons, "Kept template placement: automatic placement needs one known dedicated GPU, GPU layers, complete metadata, no draft model and no manual overrides.")
		return base, nil, nil
	}
	if policy == "balanced" {
		reserve = max(reserve, 15)
	}
	budget := limit * float64(100-reserve) / 100
	remaining := (budget - base.VRAMGiB) * gib
	var rules []string
	// Only fixed names can become CLI arguments. Anchor token_embd so it never
	// matches the much larger per_layer_token_embd tensor by suffix.
	inputs := make(map[string]ggufTensor)
	for _, part := range parts {
		for _, t := range part.Tensors {
			if isInputTensor(t.Name) {
				if _, duplicate := inputs[t.Name]; duplicate {
					return base, nil, nil
				}
				inputs[t.Name] = t
			}
		}
	}
	for _, name := range []string{"token_embd", "position_embd", "token_types", "per_layer_token_embd"} {
		t, ok := inputs[name+".weight"]
		if !ok {
			continue
		}
		if !supportsInput(device, t) || pl.lazyTensor(t) || float64(t.Size) > remaining {
			base.Reasons = append(base.Reasons, name+" keeps its template placement due to row format, on-demand loading or VRAM reserve.")
			continue
		}
		remaining -= float64(t.Size)
		rules = append(rules, "^"+name+"[.]weight$="+device)
	}
	if len(rules) == 0 {
		return base, nil, nil
	}
	flags := []string{"-ot", strings.Join(rules, ",")}
	result, err := estimate(parts, proj, ctx, kv, vram, ram, strings.TrimRight(cmd, " \t")+"\n"+strings.Join(flags, " "))
	if err != nil {
		return nil, nil, err
	}
	if result.VRAMGiB > budget || result.HostCopyGiB > base.HostCopyGiB || result.CPUGiB >= base.CPUGiB {
		return base, nil, nil
	}
	result.Reasons = append(result.Reasons, fmt.Sprintf("Input tables on %s with %d%% VRAM reserved. On-demand tables keep their original placement.", device, reserve))
	return result, flags, nil
}
