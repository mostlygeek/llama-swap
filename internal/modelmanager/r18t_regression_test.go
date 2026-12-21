package modelmanager

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

func TestInsertModelGPUCopyPreservesUnrelatedYAMLAndValidates(t *testing.T) {
	raw := []byte("# retain me\nmodels: {}\nlogLevel: warn\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members: []\n          persistent: true\n      capacity:\n        pools: {gpu0: 16000}\n")
	p := &RegisterPlan{Name: "q-g0", Group: "large", Cmd: "echo ${PORT} --model /models/shared.gguf", TTL: 600, GPUUUID: "GPU-0", Unlisted: true}
	got, _, err := insertModel(raw, p, "added")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# retain me", "persistent: true", "logLevel: warn", "CUDA_VISIBLE_DEVICES=GPU-0"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("result lacks %q:\n%s", want, got)
		}
	}
	if _, err := config.LoadConfigFromReader(bytes.NewReader(got)); err != nil {
		t.Fatalf("generated copy is invalid: %v\n%s", err, got)
	}
}

func TestRemoveModelsCleansFitSelectorsWithoutOrphanTargets(t *testing.T) {
	raw := []byte("models:\n  g0: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\n  g1: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\n  keep: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\nselectors:\n  set:\n    strategy: fit\n    targets:\n      - g0\n      - g1\n  other:\n    strategy: fit\n    targets:\n      - g0\n      - keep\n  untouched:\n    strategy: fit\n    targets:\n      - keep\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {vram: 3}\n")
	got, err := removeModels(raw, []string{"g0", "g1"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(got))
	if err != nil {
		t.Fatalf("config invalid after unregister: %v\n%s", err, got)
	}
	if _, ok := cfg.Selectors["set"]; ok {
		t.Fatal("empty selector left behind")
	}
	if targets := cfg.Selectors["other"].Targets; len(targets) != 1 || targets[0] != "keep" {
		t.Fatalf("remaining targets=%v", targets)
	}
	if targets := cfg.Selectors["untouched"].Targets; len(targets) != 1 || targets[0] != "keep" {
		t.Fatalf("unrelated selector changed: %v", targets)
	}
	if strings.Contains(string(got), "targets:\n      - g0") || strings.Contains(string(got), "targets:\n      - g1") {
		t.Fatalf("dangling target remains:\n%s", got)
	}
}

func TestInferPoolForGPUOnlyWhenUnique(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"one":  {Env: []string{"CUDA_VISIBLE_DEVICES=GPU-0"}, Capacities: map[string]int64{"pool-a": 100}},
		"same": {Env: []string{"CUDA_VISIBLE_DEVICES=GPU-0"}, Capacities: map[string]int64{"pool-a": 200}},
	}}
	if got := inferPoolForGPU(cfg, "GPU-0"); got != "pool-a" {
		t.Fatalf("unique pool=%q", got)
	}
	cfg.Models["different"] = config.ModelConfig{Env: []string{"CUDA_VISIBLE_DEVICES=GPU-0"}, Capacities: map[string]int64{"pool-b": 200}}
	if got := inferPoolForGPU(cfg, "GPU-0"); got != "" {
		t.Fatalf("ambiguous pool guessed %q", got)
	}
	if got := inferPoolForGPU(cfg, "GPU-1"); got != "" {
		t.Fatalf("unknown GPU guessed %q", got)
	}
}

func TestGPUCapacityUnitsInferGiBMiBAndRejectUnknown(t *testing.T) {
	vram := int64(24576)
	devices := []detectedGPU{{UUID: "GPU-0", VRAMMiB: vram}}
	cfg := config.Config{}
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"gib": 24, "mib": 24000, "bad": 100}}
	for pool, want := range map[string]int64{"gib": 1024, "mib": 1} {
		got, err := capacityPoolScale(cfg, pool, "GPU-0", devices, "")
		if err != nil || got != want {
			t.Fatalf("pool %s scale=%d err=%v want %d", pool, got, err, want)
		}
	}
	if _, err := capacityPoolScale(cfg, "bad", "GPU-0", devices, ""); err == nil || !strings.Contains(err.Error(), "choose the pool unit explicitly") {
		t.Fatalf("unknown units error=%v", err)
	}
}

func TestCapacityPoolUnitsPreservesConfiguredScale(t *testing.T) {
	for _, tc := range []struct{ mib, scale, want int64 }{
		{19456, 1024, 19}, {19457, 1024, 20}, {19456, 1, 19456},
	} {
		got, err := capacityPoolUnits(tc.mib, tc.scale)
		if err != nil || got != tc.want {
			t.Fatalf("capacityPoolUnits(%d, %d) = %d, %v; want %d", tc.mib, tc.scale, got, err, tc.want)
		}
	}
}

func TestGPUCapacityFitRejectsCardOrPoolOverflow(t *testing.T) {
	if err := validateGPUCapacityFits("copy", "GPU-0", "gpu0", 19000, 16384, 24, 1024); err == nil || !strings.Contains(err.Error(), "VRAM") {
		t.Fatalf("GPU overflow error=%v", err)
	}
	if err := validateGPUCapacityFits("copy", "GPU-0", "gpu0", 25000, 32768, 24, 1024); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("pool overflow error=%v", err)
	}
}
