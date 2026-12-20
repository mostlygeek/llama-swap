package modelmanager

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

func TestPlacementMemoryMargin_IndependentOfDiskMargin(t *testing.T) {
	if got := placementMemoryMarginMiB(10000); got != 512 {
		t.Fatalf("minimum memory margin=%d MiB, want 512", got)
	}
	if got := placementMemoryMarginMiB(30000); got != 900 {
		t.Fatalf("3 percent memory margin=%d MiB, want 900", got)
	}
}

func TestPlacementReservationUsesOneMarginWithinUsableCapacity(t *testing.T) {
	cfg := config.Config{Routing: config.RoutingConfig{Router: config.RouterConfig{Use: "capacity", Settings: config.RouterSettings{Capacity: &config.CapacityConfig{Placement: &config.PlacementConfig{GPUs: []config.PlacementGPU{{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24576, MarginMiB: 512}}}}}}}}
	cost := placementReservationMiB(23501, placementMarginMiB(cfg, ""))
	if cost != 23695 {
		t.Fatalf("reservation=%d MiB, want estimate plus the difference between estimated and configured margins (23695)", cost)
	}
	if cost > int64(placementVRAMBudget(cfg, "", 0)*1024) {
		t.Fatalf("reservation %d exceeds usable GPU capacity %d", cost, int64(placementVRAMBudget(cfg, "", 0)*1024))
	}
}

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

func TestRegister_CapacityRouterDoesNotRequireTemplateGroup(t *testing.T) {
	raw := []byte("models: {}\nmodelManager:\n  templates:\n    p40: {cmd: 'llama-server ${PORT}', group: missing, defaultCtx: 8192, maxCtx: 32768, kvTypes: [q8_0], ttl: 600}\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        placement:\n          gpus: [{uuid: GPU-11111111-1111-1111-1111-111111111111, capacityMiB: 24000}]\n")
	p := &RegisterPlan{Name: "new-model", Group: "missing", Cmd: "llama-server ${PORT} -m /m/new.gguf", TTL: 600, PlacementSingleMiB: 12000}
	out, _, err := insertModel(raw, p, "note")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(out))
	if err != nil || cfg.Models["new-model"].Cmd == "" || cfg.Models["new-model"].Placement.SingleMiB != 12000 {
		t.Fatalf("capacity registration failed: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "members:") {
		t.Fatalf("capacity registration added an irrelevant group:\n%s", out)
	}
}

func TestDetectedReportsEveryGPUForSettings(t *testing.T) {
	makeGPU := func(index int, uuid string) hw.Accelerator {
		name := "Tesla P40"
		bytes := uint64(24 * gib)
		return hw.Accelerator{Index: index, UUID: uuid, Kind: "gpu", Model: &name, Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &bytes}}
	}
	m := &Manager{hardware: &hw.HardwareSnapshot{Accelerators: []hw.Accelerator{makeGPU(0, "GPU-0"), makeGPU(1, "GPU-1")}}}
	detected := m.detected()
	if len(detected.GPUs) != 2 || detected.GPUs[0].Index != 0 || detected.GPUs[1].Index != 1 || detected.VRAMGiB != 24 {
		t.Fatalf("detected GPU list/limit = %+v", detected)
	}
}

func TestRegister_InferSingleConfiguredPool(t *testing.T) {
	cfg := config.Config{}
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"only": 100}}
	if got := inferPoolForGPU(cfg, "GPU-unknown"); got != "only" {
		t.Fatalf("single configured pool was not inferred: %q", got)
	}
}

func TestRegister_AutomaticContextUsesKVAndSmallestGPU(t *testing.T) {
	cfg := config.Config{}
	cfg.ModelManager.FreeMarginPercent = 0
	cfg.ModelManager.RAMGiB = 64
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Placement: &config.PlacementConfig{GPUs: []config.PlacementGPU{
		{UUID: "GPU-small", CapacityMiB: 8192},
		{UUID: "GPU-large", CapacityMiB: 24576},
	}}}
	m := New("", "", nil)
	h := &ggufHeader{Arch: "q", Meta: map[string]any{
		"q.block_count": int64(32), "q.attention.head_count": int64(32),
		"q.attention.head_count_kv": int64(8), "q.embedding_length": int64(4096),
		"q.context_length": int64(262144),
	}, Tensors: []ggufTensor{{Name: "blk.0.attn_q.weight", Size: 5 << 30}}}
	cmd := "llama-server -ngl all -np 2"
	q8, err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "q8_0", cmd, "manual", 5)
	if err != nil {
		t.Fatal(err)
	}
	f16, err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "f16", cmd, "manual", 5)
	if err != nil {
		t.Fatal(err)
	}
	if q8 < f16 || q8 > 524288 || f16 > 524288 || q8%2 != 0 || f16%2 != 0 {
		t.Fatalf("q8 context=%d f16 context=%d", q8, f16)
	}
	different := false
	for capacity := int64(6000); capacity <= 24576; capacity += 512 {
		cfg.Routing.Router.Settings.Capacity.Placement.GPUs[0].CapacityMiB = capacity
		q8, q8Err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "q8_0", cmd, "manual", 5)
		f16, f16Err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "f16", cmd, "manual", 5)
		if q8Err == nil && f16Err == nil && q8 > f16 {
			different = true
			break
		}
	}
	if !different {
		t.Fatal("q8_0 did not permit a larger automatic context than f16 at any tested GPU budget")
	}
	if parsePlacement(cmd).seqs != 2 {
		t.Fatal("-np 2 was not counted as two context slots")
	}
	cfg.Routing.Router.Settings.Capacity.Placement.GPUs[0].CapacityMiB = 1024
	if _, err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "f16", cmd, "manual", 5); err == nil {
		t.Fatal("non-fitting model was accepted")
	} else if coded, ok := err.(interface{ ErrorCode() string }); !ok || coded.ErrorCode() != "gpu_capacity_insufficient" {
		t.Fatalf("non-fitting model error code=%v", err)
	}
}

func TestContextCandidatesIncludeConfiguredPerRequestMaximum(t *testing.T) {
	candidates := contextCandidates(196608)
	want := []int{8192, 12288, 16384, 24576, 32768, 49152, 65536, 98304, 131072, 196608}
	if len(candidates) != len(want) {
		t.Fatalf("context candidates=%v, want %v", candidates, want)
	}
	for i := range want {
		if candidates[i] != want[i] {
			t.Fatalf("context candidates=%v, want %v", candidates, want)
		}
	}
	if total := candidates[len(candidates)-1] * 2; total != 393216 {
		t.Fatalf("two slots at 196608 per request produce context %d, want 393216", total)
	}
}

func TestRegister_PlacementAutomaticWritesSingleEntryAndContext(t *testing.T) {
	root := t.TempDir()
	modelDir := filepath.Join(root, "models")
	modelPath := filepath.Join(modelDir, "org", "repo", "m.gguf")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, fixtureModel(t), 0o640); err != nil {
		t.Fatal(err)
	}
	raw := []byte("models: {}\nmodelManager:\n  enabled: true\n  ramGiB: 64\n  freeMarginPercent: 0\n  dirs: [{id: models, path: " + quote(modelDir) + "}]\n  templates:\n    p40: {cmd: 'llama-server ${PORT} -ngl all -np 2', group: missing, defaultCtx: 8192, maxCtx: 65536, kvTypes: [q8_0, f16], ttl: 600}\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        placement:\n          gpus:\n            - {uuid: GPU-11111111-1111-1111-1111-111111111111, capacityMiB: 24000}\n            - {uuid: GPU-22222222-2222-2222-2222-222222222222, capacityMiB: 12000}\n")
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	m := New("", "", nil)
	req := RegisterRequest{Name: "q35moe", Template: "p40", Dir: "models", Repo: "org/repo", File: "m.gguf", CtxAuto: true, KVType: "q8_0", Policy: "manual"}
	plan, err := m.plan(cfg, raw, req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Ctx != 65536 || plan.CtxPerSlot != 32768 || plan.Sequences != 2 || plan.PlacementSingleMiB <= 0 {
		t.Fatalf("automatic plan context=%d perSlot=%d slots=%d singleMiB=%d", plan.Ctx, plan.CtxPerSlot, plan.Sequences, plan.PlacementSingleMiB)
	}
	for _, set := range []RegisterRequest{
		{GPU: "GPU-11111111-1111-1111-1111-111111111111"},
		{GPUPools: map[string]string{"GPU-11111111-1111-1111-1111-111111111111": "vram"}},
		{GPUPoolUnits: map[string]string{"GPU-11111111-1111-1111-1111-111111111111": "MiB"}},
	} {
		set.Name, set.Template, set.Dir, set.Repo, set.File = req.Name, req.Template, req.Dir, req.Repo, req.File
		set.CtxAuto, set.KVType, set.Policy, set.Reserve = req.CtxAuto, req.KVType, req.Policy, req.Reserve
		if _, err := m.plan(cfg, raw, set); err == nil || !strings.Contains(err.Error(), "Automatic Fulcro placement") {
			t.Fatalf("ignored placement-incompatible request fields: request=%+v err=%v", set, err)
		}
	}
	if strings.Contains(plan.Cmd, "CUDA_VISIBLE_DEVICES") || strings.Contains(string(plan.newRaw), "members:") || !strings.Contains(string(plan.newRaw), "singleMiB:") {
		t.Fatalf("placement registration should be one unpinned model with singleMiB:\n%s", plan.newRaw)
	}
	if _, err := config.LoadConfigFromReader(bytes.NewReader(plan.newRaw)); err != nil {
		t.Fatalf("candidate invalid: %v\n%s", err, plan.newRaw)
	}
	applyPlan, err := m.plan(cfg, raw, req)
	if err != nil || applyPlan.Ctx != plan.Ctx || applyPlan.PlacementSingleMiB != plan.PlacementSingleMiB || applyPlan.PlanSHA != plan.PlanSHA {
		t.Fatalf("preview/apply plan mismatch: preview=%+v apply=%+v error=%v", plan, applyPlan, err)
	}
}

func TestRegisterInspect_GGUFWithoutOptionalMetadataIsValid(t *testing.T) {
	root := t.TempDir()
	modelDir := filepath.Join(root, "models")
	modelPath := filepath.Join(modelDir, "manual.gguf")
	if err := os.MkdirAll(modelDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, fixtureModel(t), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{ModelManager: config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "models", Path: modelDir}}}}
	body, _ := json.Marshal(registerInspectRequest{Dir: "models", File: "manual.gguf"})
	req := httptest.NewRequest("POST", "/register/inspect", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	New("", "", nil).handleRegisterInspect(rec, req, cfg)
	if rec.Code != 200 {
		t.Fatalf("inspect status=%d body=%s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["reasoning"] != false || got["repo"] != "" || got["contextLength"] != float64(32768) {
		t.Fatalf("optional metadata response=%v", got)
	}
}

func TestRegisterInspect_ReportsReasoningRepoAndCompatibleProjector(t *testing.T) {
	root := t.TempDir()
	modelDir := filepath.Join(root, "models")
	repoDir := filepath.Join(modelDir, "owner", "repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	modelData := buildGGUF(t, []kv{
		{"general.architecture", 8, "qwen3vl"}, {"qwen3vl.context_length", 4, uint32(65536)},
		{"qwen3vl.embedding_length", 4, uint32(2048)}, {"clip.vision.projection_dim", 4, uint32(2048)},
		{"tokenizer.chat_template", 8, "{% set enable_thinking = true %}<think>"},
		{"general.repo_url", 8, "https://huggingface.co/owner/repo/blob/main/LICENSE"},
	}, nil)
	projectorData := buildGGUF(t, []kv{{"general.architecture", 8, "clip"}, {"clip.vision.projection_dim", 4, uint32(2048)}, {"clip.projector_type", 8, "mlp"}}, nil)
	if err := os.WriteFile(filepath.Join(repoDir, "model.gguf"), modelData, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "mmproj-f16.gguf"), projectorData, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{ModelManager: config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "models", Path: modelDir}}}}
	body, _ := json.Marshal(registerInspectRequest{Dir: "models", Repo: "owner/repo", File: "model.gguf"})
	rec := httptest.NewRecorder()
	New("", "", nil).handleRegisterInspect(rec, httptest.NewRequest("POST", "/register/inspect", bytes.NewReader(body)), cfg)
	if rec.Code != 200 {
		t.Fatalf("inspect status=%d body=%s", rec.Code, rec.Body)
	}
	var got struct {
		ContextLength    int64    `json:"contextLength"`
		Reasoning        bool     `json:"reasoning"`
		ReasoningDefault string   `json:"reasoningDefault"`
		Projectors       []string `json:"projectors"`
		ProjectorDefault string   `json:"projectorDefault"`
		Repo             string   `json:"repo"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ContextLength != 65536 || !got.Reasoning || got.ReasoningDefault != "on" || got.Repo != "owner/repo" || len(got.Projectors) != 1 || got.Projectors[0] != "mmproj-f16.gguf" || got.ProjectorDefault != "mmproj-f16.gguf" {
		t.Fatalf("inspection=%+v", got)
	}
}

func TestModelRepositoryUsesBaseModelRepoWhenPrimaryIsNotARepository(t *testing.T) {
	meta := map[string]any{
		"general.repo_url":              "https://huggingface.co/unsloth",
		"general.base_model.0.repo_url": "https://huggingface.co/base/model/tree/main",
		"general.license.link":          "https://huggingface.co/base/model/blob/main/LICENSE",
	}
	if got := modelRepository(meta); got != "base/model" {
		t.Fatalf("base model repo=%q", got)
	}
	if got := modelRepository(map[string]any{"general.repo_url": "https://huggingface.co/unsloth", "general.license.link": "https://huggingface.co/base/model/blob/main/LICENSE"}); got != "" {
		t.Fatalf("license link exposed as model repository: %q", got)
	}
}

func TestRegister_SyntheticMoEAndDenseCapacityNumbers(t *testing.T) {
	vendor, model := "NVIDIA", "Tesla P40"
	size := uint64(24 << 30)
	m := &Manager{hardware: &hw.HardwareSnapshot{Accelerators: []hw.Accelerator{{Kind: "gpu", UUID: "GPU-11111111-1111-1111-1111-111111111111", Vendor: &vendor, Model: &model, Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &size}}}}}
	cfg := config.Config{}
	cfg.ModelManager = config.ModelManagerConfig{RAMGiB: 128, FreeMarginPercent: 5}
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Placement: &config.PlacementConfig{GPUs: []config.PlacementGPU{{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24576}}}}
	for _, tc := range []struct {
		name, arch               string
		kvHeads                  int64
		weights, token, perLayer int64
	}{
		{"qwen35moe", "qwen35moe", 8, 18 << 30, 512 << 20, 256 << 20},
		{"dense", "qwen3", 32, 15 << 30, 256 << 20, 256 << 20},
	} {
		h := &ggufHeader{Arch: tc.arch, Meta: map[string]any{
			tc.arch + ".block_count": int64(48), tc.arch + ".attention.head_count": int64(32),
			tc.arch + ".attention.head_count_kv": tc.kvHeads, tc.arch + ".embedding_length": int64(4096),
			tc.arch + ".context_length": int64(262144),
		}, Tensors: []ggufTensor{{Name: "blk.0.attn_q.weight", Size: tc.weights}, {Name: "token_embd.weight", Size: tc.token, Type: 20, Ne0: 2048}, {Name: "per_layer_token_embd.weight", Size: tc.perLayer, Type: 20, Ne0: 128}}}
		ctx, err := m.chooseContext(cfg, cfg.ModelManager, "", 262144, []*ggufHeader{h}, 0, "q8_0", "llama-server -ngl 10", "gpu", 5)
		if err != nil {
			t.Fatalf("%s context: %v", tc.name, err)
		}
		e, flags, err := m.proposePlacementForConfig(cfg, []*ggufHeader{h}, 0, ctx, "q8_0", 24*0.95, 128, "llama-server -ngl 10", "gpu", 5)
		if err != nil {
			t.Fatalf("%s placement: %v", tc.name, err)
		}
		singleMiB := int64(math.Ceil(e.VRAMGiB * 1024 * 1.05))
		t.Logf("%s ctx=%d singleMiB=%d ot=%q VRAM=%.3f", tc.name, ctx, singleMiB, strings.Join(flags, " "), e.VRAMGiB)
	}
}

func TestCapacityPoolScale_UsesExplicitUnitWhenTotalIsAmbiguous(t *testing.T) {
	device := detectedGPU{UUID: "GPU-test", VRAMMiB: 24 << 10}
	cfg := config.Config{}
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"pool": 24}}

	scale, err := capacityPoolScale(cfg, "pool", device.UUID, []detectedGPU{device}, "GiB")
	if err != nil {
		t.Fatal(err)
	}
	if scale != 1024 || cfg.Routing.Router.Settings.Capacity.Pools["pool"] != 24 {
		t.Fatalf("scale=%d pool total=%d", scale, cfg.Routing.Router.Settings.Capacity.Pools["pool"])
	}
	if err := validateGPUCapacityFits("q", device.UUID, "pool", 12<<10, device.VRAMMiB, 24, scale); err != nil {
		t.Fatalf("model that fits the explicit GiB pool was rejected: %v", err)
	}
}

func TestCapacityPoolScale_KeepsInferenceForMatchingTotal(t *testing.T) {
	device := detectedGPU{UUID: "GPU-test", VRAMMiB: 24 << 10}
	cfg := config.Config{}
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"pool": 24 << 10}}

	scale, err := capacityPoolScale(cfg, "pool", device.UUID, []detectedGPU{device}, "GiB")
	if err != nil || scale != 1 {
		t.Fatalf("inferred scale=%d error=%v", scale, err)
	}
}
