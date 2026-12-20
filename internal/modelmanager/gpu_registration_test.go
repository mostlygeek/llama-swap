package modelmanager

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

func gpuString(s string) *string { return &s }

func TestRegister_SelectedGPUCreatesOneModel(t *testing.T) {
	root := t.TempDir()
	modelDir := filepath.Join(root, "models")
	modelPath := filepath.Join(modelDir, "org", "repo", "m-Q4.gguf")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, fixtureModel(t), 0o640); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.yaml")
	raw := []byte("models: {}\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: [{id: models, path: " + quote(modelDir) + "}]\n  templates:\n    p40: {cmd: 'llama-server ${PORT}', group: large, defaultCtx: 8192, maxCtx: 32768, kvTypes: [q8_0], ttl: 600}\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members: []\n      capacity:\n        pools: {gpu0: 24576, gpu1: 24576}\n")
	if err := os.WriteFile(cfgPath, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	mem := uint64(24 << 30)
	m := New(cfgPath, "", nil)
	m.SetHardware(&hw.HardwareSnapshot{Accelerators: []hw.Accelerator{
		{Index: 0, Kind: "gpu", UUID: "GPU-0", Model: gpuString("P40-A"), Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &mem}},
		{Index: 1, Kind: "gpu", UUID: "GPU-1", Model: gpuString("P40-B"), Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &mem}},
	}})
	cfg.ModelManager = config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "models", Path: modelDir}}, Templates: map[string]config.ModelManagerTemplate{"p40": {Cmd: "llama-server ${PORT}", Group: "large", DefaultCtx: 8192, MaxCtx: 32768, KVTypes: []string{"q8_0"}, TTL: 600}}}.WithDefaults()
	m.Attach(cfg, &fakeRuntime{})
	req := RegisterRequest{Name: "q35", Template: "p40", Dir: "models", Repo: "org/repo", File: "m-Q4.gguf", Ctx: 8192, KVType: "q8_0", GPU: "GPU-1", GPUPools: map[string]string{"GPU-1": "gpu1"}}
	plan, err := m.plan(cfg, raw, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.GPUModels) != 1 || plan.GPUModels[0].ID != "q35" || plan.GPUUUID != "GPU-1" {
		t.Fatalf("GPU plan=%+v", plan.GPUModels)
	}
	candidate, err := m.loadCandidate(cfgPath, plan.newRaw)
	if err != nil {
		t.Fatalf("candidate config invalid: %v\n%s", err, plan.newRaw)
	}
	if len(candidate.Models) != 1 || !slices.Contains(candidate.Models["q35"].Env, "CUDA_VISIBLE_DEVICES=GPU-1") {
		t.Fatalf("models=%+v", candidate.Models)
	}
	if !bytes.Contains(plan.newRaw, []byte("gpu1:")) {
		t.Fatalf("selected card reservation missing:\n%s", plan.newRaw)
	}
	req.Name = "q36"
	req.GPU = "auto"
	if _, err := m.plan(cfg, raw, req); err == nil {
		t.Fatal("automatic GPU-set registration still accepted")
	}
}
