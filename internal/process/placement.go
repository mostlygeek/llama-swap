package process

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type GPUPlacement struct {
	UUIDs   []string
	Bytes   []int64
	Context int
}

func copyGPUPlacement(plan GPUPlacement) GPUPlacement {
	return GPUPlacement{
		UUIDs:   append([]string(nil), plan.UUIDs...),
		Bytes:   append([]int64(nil), plan.Bytes...),
		Context: plan.Context,
	}
}

func validateGPUPlacement(plan GPUPlacement) error {
	if len(plan.UUIDs) == 0 {
		return fmt.Errorf("GPU placement requires at least one GPU UUID")
	}
	if len(plan.UUIDs) != len(plan.Bytes) {
		return fmt.Errorf("GPU placement has %d UUIDs but %d byte budgets", len(plan.UUIDs), len(plan.Bytes))
	}
	seen := make(map[string]struct{}, len(plan.UUIDs))
	for i, uuid := range plan.UUIDs {
		if uuid == "" || strings.TrimSpace(uuid) != uuid {
			return fmt.Errorf("GPU placement UUID %d is empty or has surrounding whitespace", i)
		}
		if strings.ContainsAny(uuid, ",\t\n\r =\"'") {
			return fmt.Errorf("GPU placement UUID %d contains an invalid character: %q", i, uuid)
		}
		if _, ok := seen[uuid]; ok {
			return fmt.Errorf("GPU placement has duplicate UUID %q", uuid)
		}
		seen[uuid] = struct{}{}
		if plan.Bytes[i] <= 0 {
			return fmt.Errorf("GPU placement byte budget %d for %q must be positive", i, uuid)
		}
	}
	if plan.Context < 0 {
		return fmt.Errorf("GPU placement context must be zero or positive")
	}
	return nil
}

func sameGPUPlacement(a, b *GPUPlacement) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Context == b.Context && slices.Equal(a.UUIDs, b.UUIDs) && slices.Equal(a.Bytes, b.Bytes)
}

func checkReadyPlacement(current, want *GPUPlacement) error {
	if current == nil {
		return fmt.Errorf("process is ready without a GPU placement")
	}
	if !sameGPUPlacement(current, want) {
		return fmt.Errorf("process is ready with an incompatible GPU placement")
	}
	return nil
}

func normalizePlacedFlag(arg string) string {
	if !strings.HasPrefix(arg, "-") {
		return ""
	}
	name := strings.TrimLeft(arg, "-")
	if i := strings.IndexByte(name, '='); i >= 0 {
		name = name[:i]
	}
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

func isManualPlacementFlag(arg string) bool {
	normalized := normalizePlacedFlag(arg)
	switch normalized {
	case "gpu-layers", "n-gpu-layers", "ngl", "gpu-layers-draft", "ngld",
		"tensor-split", "ts", "split-mode", "sm", "main-gpu", "mg",
		"device", "dev", "fit", "cpu", "no-gpu", "cpu-moe", "cmoe",
		"ncmoe", "n-cpu-moe", "nm", "override-tensor", "ot",
		"no-cpu-ffn", "ncffn", "n-cpu-ffn", "moe-cache-mib", "moe-cache-limit",
		"no-kv-offload", "nkvo", "kv-offload", "kvo",
		"no-op-offload", "opo", "op-offload",
		"speculative-draft", "draft-vars":
		return true
	}
	// MTP uses the main model weights and is safe with managed placement.
	if normalized == "spec-type" || normalized == "spec-draft-n-max" {
		return false
	}
	// Reject wildcard flag categories via prefix matching
	if strings.HasPrefix(normalized, "spec") || strings.HasPrefix(normalized, "moe-cache-") ||
		normalized == "md" || normalized == "draft-model" ||
		normalized == "model-draft" || normalized == "mmproj" ||
		normalized == "no-mmproj-offload" {
		return true
	}
	return false
}

func isDirectLlamaServerBinary(arg string) bool {
	base := strings.ToLower(filepath.Base(arg))
	return base == "llama-server" || base == "llama-server.exe"
}

func envKey(entry string) string {
	if i := strings.IndexByte(entry, '='); i >= 0 {
		return entry[:i]
	}
	return entry
}

func isPlacementLLAMAArg(key string) bool {
	const prefix = "LLAMA_ARG_"
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	suffix := strings.ToUpper(strings.TrimPrefix(key, prefix))
	for _, name := range []string{"GPU_LAYERS", "DEVICE", "TENSOR_SPLIT", "SPLIT_MODE", "MAIN_GPU", "FIT", "CPU", "OVERRIDE_TENSOR", "NGL", "KV_OFFLOAD", "MOE_CACHE_MIB", "OP_OFFLOAD", "CTX_SIZE", "DRAFT", "MOE_CACHE"} {
		if strings.Contains(suffix, name) {
			return true
		}
	}
	return false
}

func isUnsafePlacedEnvKey(key string) bool {
	switch strings.ToUpper(key) {
	case "CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES",
		"ZE_AFFINITY_MASK", "ONEAPI_DEVICE_SELECTOR", "CUDA_DEVICE_ORDER":
		return true
	}
	return isPlacementLLAMAArg(key)
}

func validatePlacedArgs(args []string) error {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		normalized := normalizePlacedFlag(arg)
		if normalized == "spec-type" || normalized == "spec-draft-n-max" {
			value := ""
			if _, inline, ok := strings.Cut(arg, "="); ok {
				value = inline
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				value = args[i]
			}
			if normalized == "spec-type" && value != "draft-mtp" {
				return fmt.Errorf("manual placement flag %q conflicts with GPU placement; only --spec-type=draft-mtp is supported", arg)
			}
			if normalized == "spec-draft-n-max" {
				n, err := strconv.Atoi(value)
				if err != nil || n <= 0 {
					return fmt.Errorf("manual placement flag %q requires a positive integer", arg)
				}
			}
			continue
		}
		if isManualPlacementFlag(arg) {
			return fmt.Errorf("manual placement flag %q conflicts with GPU placement", arg)
		}
	}
	return nil
}

func validatePlacedCommand(model config.ModelConfig) error {
	args, err := model.SanitizedCommand()
	if err != nil {
		return fmt.Errorf("invalid GPU placement command: %w", err)
	}
	if len(args) == 0 || !isDirectLlamaServerBinary(args[0]) {
		return fmt.Errorf("GPU placement requires a direct llama-server binary")
	}
	if err := validatePlacedArgs(args); err != nil {
		return err
	}
	for _, entry := range model.Env {
		if key := envKey(entry); isUnsafePlacedEnvKey(key) {
			return fmt.Errorf("environment override %q conflicts with GPU placement", key)
		}
	}
	return nil
}

func ValidateGPUCommand(model config.ModelConfig) error {
	return validatePlacedCommand(model)
}

func tensorSplitRatios(bytes []int64) string {
	parts := make([]string, len(bytes))
	for i, b := range bytes {
		if b > 0 {
			parts[i] = strconv.FormatInt(b, 10)
		} else {
			parts[i] = "0"
		}
	}
	return strings.Join(parts, ",")
}

func stripContextFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch normalizePlacedFlag(args[i]) {
		case "ctx-size", "c":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func buildPlacedArgs(args []string, plan *GPUPlacement) []string {
	out := append([]string(nil), args...)
	if plan.Context > 0 {
		out = stripContextFlags(out)
	}
	out = append(out, "--gpu-layers", "all", "--fit", "off")
	if len(plan.UUIDs) == 1 {
		out = append(out, "--split-mode", "none")
	} else {
		out = append(out, "--split-mode", "layer", "--tensor-split", tensorSplitRatios(plan.Bytes))
	}
	if plan.Context > 0 {
		out = append(out, "--ctx-size", strconv.Itoa(plan.Context))
	}
	return out
}

func buildPlacedEnv(inherited, configured []string, plan *GPUPlacement) []string {
	env := make([]string, 0, len(inherited)+len(configured)+1)
	for _, entry := range inherited {
		if !isUnsafePlacedEnvKey(envKey(entry)) {
			env = append(env, entry)
		}
	}
	for _, entry := range configured {
		if !isUnsafePlacedEnvKey(envKey(entry)) {
			env = append(env, entry)
		}
	}
	return append(env, "CUDA_VISIBLE_DEVICES="+strings.Join(plan.UUIDs, ","))
}

func (p *ProcessCommand) EnsureReadyPlaced(ctx context.Context, timeout time.Duration, plan GPUPlacement) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	placed := copyGPUPlacement(plan)
	if err := validateGPUPlacement(placed); err != nil {
		return err
	}
	if err := validatePlacedCommand(p.config); err != nil {
		return err
	}
	req := startReq{
		timeout:   timeout,
		respond:   make(chan error, 1),
		placement: &placed,
	}
	select {
	case p.startCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
	select {
	case err := <-req.respond:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-p.parentCtx.Done():
		return fmt.Errorf("[%s] shutdown", p.id)
	}
}
