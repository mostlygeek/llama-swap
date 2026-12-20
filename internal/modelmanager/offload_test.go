package modelmanager

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

func testGPU(vendor, kind string, gb uint64) *hw.HardwareSnapshot {
	size := gb << 30
	return &hw.HardwareSnapshot{Accelerators: []hw.Accelerator{{Kind: "gpu", Vendor: &vendor, Memory: hw.AcceleratorMemory{Kind: kind, CapacityBytes: &size}}}}
}

func TestModelManager_AdaptivePlacement(t *testing.T) {
	data := fixtureModel(t)
	h, err := parseGGUFHeader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	h.Tensors = []ggufTensor{
		{Name: "token_embd.weight", Size: 1 << 30, Type: 20, Ne0: 2048},
		{Name: "per_layer_token_embd.weight", Size: 11 << 30, Type: 20, Ne0: 128},
		{Name: "output.weight", Size: 5 << 30, Type: 12, Ne0: 2048},
	}
	m := &Manager{hardware: testGPU("NVIDIA", "dedicated", 8)}
	check := func(cmd, policy string, reserve int, want string) {
		t.Helper()
		e, flags, err := m.proposePlacement([]*ggufHeader{h}, 0, 1024, "f16", 48, 16, cmd, policy, reserve)
		if err != nil || strings.Join(flags, " ") != want || e.LazyGiB != 11 || e.HostCopyGiB != 0 {
			t.Fatalf("%v %v %v", e, flags, err)
		}
	}
	const cmd = "llama-server -ngl all --no-mmap"
	check(cmd, "gpu", 5, "-ot ^token_embd[.]weight$=CUDA0")
	check(cmd, "balanced", 5, "")
	check(cmd, "gpu", 20, "")
	check(cmd, "manual", 0, "")
	check(cmd+" --spec-type draft-mtp", "gpu", 5, "")
	check(cmd+" --model-draft /model.gguf", "gpu", 0, "")
	m.hardware.Accelerators = append(m.hardware.Accelerators, m.hardware.Accelerators[0])
	check(cmd, "gpu", 0, "")
	m.hardware = testGPU("NVIDIA", "dedicated", 8)
	check(cmd+" -ot ^token_embd=CPU", "gpu", 5, "")
	check("llama-server -ngl 0", "gpu", 5, "")
	m.hardware = testGPU("AMD", "dedicated", 16)
	check(cmd, "gpu", 0, "")
	h.Tensors[0].Type = 1
	check(cmd+" --device ROCm0", "gpu", 5, "-ot ^token_embd[.]weight$=ROCm0")
	check(cmd+" --device Vulkan0", "gpu", 5, "-ot ^token_embd[.]weight$=Vulkan0")
	check(cmd+" --device Vulkan0,CPU", "gpu", 5, "")
	m.hardware = testGPU("Intel", "unified", 32)
	check(cmd+" --device SYCL0", "gpu", 5, "")
	m.hardware = nil
	check(cmd, "gpu", 0, "")
}

func TestModelManager_AdaptivePlacementUsesSameTypePlacementGPUs(t *testing.T) {
	data := fixtureModel(t)
	h, err := parseGGUFHeader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	h.Tensors = []ggufTensor{{Name: "token_embd.weight", Size: 1 << 30, Type: 20, Ne0: 2048}, {Name: "blk.0.attn_q.weight", Size: 1 << 30}}
	vendor, model := "NVIDIA", "Tesla P40"
	size := uint64(16 << 30)
	accel := func(index int, uuid string) hw.Accelerator {
		return hw.Accelerator{Index: index, UUID: uuid, Kind: "gpu", Vendor: &vendor, Model: &model, Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &size}}
	}
	m := &Manager{hardware: &hw.HardwareSnapshot{Accelerators: []hw.Accelerator{accel(0, "GPU-0"), accel(1, "GPU-1")}}}
	cfg := config.Config{}
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Placement: &config.PlacementConfig{GPUs: []config.PlacementGPU{{UUID: "GPU-0", CapacityMiB: 16384}, {UUID: "GPU-1", CapacityMiB: 16384}}}}
	_, flags, err := m.proposePlacementForConfig(cfg, []*ggufHeader{h}, 0, 1024, "f16", 16, 16, "llama-server -ngl all", "gpu", 0)
	if err != nil || strings.Join(flags, " ") != "-ot ^token_embd[.]weight$=CUDA0" {
		t.Fatalf("same-type placement flags=%v error=%v", flags, err)
	}
	different := "RTX"
	m.hardware.Accelerators[1].Model = &different
	_, flags, err = m.proposePlacementForConfig(cfg, []*ggufHeader{h}, 0, 1024, "f16", 16, 16, "llama-server -ngl all", "gpu", 0)
	if err != nil || len(flags) != 0 {
		t.Fatalf("mixed GPU types received automatic flags=%v error=%v", flags, err)
	}
	m.hardware.Accelerators[1].Model = &model
	_, flags, err = m.proposePlacementForConfig(cfg, []*ggufHeader{h}, 0, 1024, "f16", 16, 16, "llama-server -ngl all --tensor-split 1,1", "gpu", 0)
	if err != nil || len(flags) != 0 {
		t.Fatalf("split command received automatic flags=%v error=%v", flags, err)
	}
}

func TestModelManager_RegistrationUsesLocalPlacement(t *testing.T) {
	m, _, root, _ := newTestManager(t, true, []string{"secret"})
	m.SetHardware(testGPU("NVIDIA", "dedicated", 16))
	path := filepath.Join(root, "org", "repo", "m.gguf")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, fixtureModel(t), 0644); err != nil {
		t.Fatal(err)
	}
	req := RegisterRequest{Name: "auto-model", Template: "p40", Dir: "cold", Repo: "org/repo", File: "m.gguf", Ctx: 8192, Policy: "gpu", Reserve: 5}
	w := call(m, "POST", "/api/manager/register/preview", "secret", req, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "^token_embd[.]weight$=CUDA0") {
		t.Fatalf("preview %d %s", w.Code, w.Body)
	}
	req.Policy = "gpu --bad"
	if w := call(m, "POST", "/api/manager/register/preview", "secret", req, nil); w.Code != 400 {
		t.Fatal(w.Code)
	}
}
