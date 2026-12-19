package modelmanager

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

func stringPtr(s string) *string { return &s }

func TestFitSelectorAvailability(t *testing.T) {
	for _, tc := range []struct {
		name string
		use  string
		want bool
	}{
		{"capacity", "capacity", true}, {"group", "group", false}, {"unset defaults", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{}
			cfg.Routing.Router.Use = tc.use
			got, _ := fitSelectorAvailability(cfg)
			if got != tc.want {
				t.Fatalf("available=%v want %v", got, tc.want)
			}
		})
	}
}

func TestInsertFitSelectorPreservesOtherYAML(t *testing.T) {
	raw := []byte("# keep comment\nmodels:\n  original:\n    cmd: 'echo ${PORT}'\n    mystery: keep-me\n  x-g0: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\n  x-g1: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\nselectors:\n  existing:\n    strategy: pin\n    targets: [original]\nother: keep-too\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {vram: 2}\n")
	got, err := insertFitSelector(raw, "x", []string{"x-g0", "x-g1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# keep comment", "mystery: keep-me", "other: keep-too", "existing:", "strategy: fit", "- \"x-g0\"", "- \"x-g1\""} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("result lacks %q:\n%s", want, got)
		}
	}
	if _, err := config.LoadConfigFromReader(bytes.NewReader(got)); err != nil {
		t.Fatalf("selector YAML not accepted: %v\n%s", err, got)
	}
}

func TestInsertModelGPUCopyPreservesUnknownYAMLAndValidates(t *testing.T) {
	raw := []byte("# retain me\nmodels: {}\nother: unchanged\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members: []\n          mystery: keep\n      capacity:\n        pools: {gpu0: 16000}\n")
	p := &RegisterPlan{Name: "q-g0", Group: "large", Cmd: "echo ${PORT} --model /models/shared.gguf", TTL: 600, GPUUUID: "GPU-0", Capacities: map[string]int64{"gpu0": 12000}, Unlisted: true}
	got, _, err := insertModel(raw, p, "added")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# retain me", "mystery: keep", "other: unchanged", "CUDA_VISIBLE_DEVICES=GPU-0", "capacities: {\"gpu0\": 12000}", "unlisted: true"} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("result lacks %q:\n%s", want, got)
		}
	}
	if _, err := config.LoadConfigFromReader(bytes.NewReader(got)); err != nil {
		t.Fatalf("generated copy is invalid: %v\n%s", err, got)
	}
}

func TestRemoveModelsCleansFitSelectorsWithoutOrphanTargets(t *testing.T) {
	raw := []byte("models:\n  g0: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\n  g1: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\n  keep: {cmd: 'echo ${PORT}', capacities: {vram: 1}}\nselectors:\n  set:\n    strategy: fit\n    targets:\n      - g0\n      - g1\n  other:\n    strategy: fit\n    targets:\n      - g0\n      - keep\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {vram: 3}\n")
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
	if got := cfg.Selectors["other"].Targets; len(got) != 1 || got[0] != "keep" {
		t.Fatalf("remaining targets=%v", got)
	}
	if strings.Contains(string(got), "targets:\n      - g0") {
		t.Fatal("dangling target remains")
	}
}

func TestRegisterAutomaticGPUSetPlansFitSelectorWithDistinctPools(t *testing.T) {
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
	raw := []byte("# retain unknown config\nmacros:\n  server-p40: /bin/llama-server --port ${PORT}\nmodels: {}\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: [{id: cold, path: " + quote(modelDir) + "}]\n  templates:\n    p40: {cmd: '${server-p40}', group: large, defaultCtx: 8192, maxCtx: 32768, kvTypes: [q8_0], ttl: 600}\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members: []\n      capacity:\n        pools: {gpu0: 16000, gpu1: 16000}\nother: preserve-me\n")
	if err := os.WriteFile(cfgPath, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m := New(cfgPath, "", nil)
	m.Attach(cfg, &fakeRuntime{})
	mem0, mem1 := uint64(16<<30), uint64(24<<30)
	m.SetHardware(&hw.HardwareSnapshot{Memory: hw.SystemMemory{CapacityBytes: 32 << 30}, Accelerators: []hw.Accelerator{
		{Index: 0, Kind: "gpu", UUID: "GPU-0", Model: stringPtr("P40-A"), Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &mem0}},
		{Index: 1, Kind: "gpu", UUID: "GPU-1", Model: stringPtr("P40-B"), Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &mem1}},
	}})
	cfg.ModelManager = config.ModelManagerConfig{Dirs: []config.ModelManagerDir{{ID: "cold", Path: modelDir}}, Templates: map[string]config.ModelManagerTemplate{"p40": {Cmd: "${server-p40}", Group: "large", DefaultCtx: 8192, MaxCtx: 32768, KVTypes: []string{"q8_0"}, TTL: 600}}}.WithDefaults()
	m.Attach(cfg, &fakeRuntime{})
	plan, err := m.plan(cfg, raw, RegisterRequest{Name: "q35", Template: "p40", Dir: "cold", Repo: "org/repo", File: "m-Q4.gguf", Ctx: 8192, KVType: "q8_0", GPU: "auto", GPUPools: map[string]string{"GPU-0": "gpu0", "GPU-1": "gpu1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gpuTargetIDs(plan.GPUModels), []string{"q35-g0", "q35-g1"}) {
		t.Fatalf("targets: %+v", plan.GPUModels)
	}
	candidate, err := m.loadCandidate(cfgPath, plan.newRaw)
	if err != nil {
		t.Fatalf("candidate invalid: %v\n%s", err, plan.newRaw)
	}
	if got := candidate.Selectors["q35"].Targets; !slices.Equal(got, []string{"q35-g0", "q35-g1"}) {
		t.Fatalf("selector targets=%v", got)
	}
	for id, want := range map[string]string{"q35-g0": "GPU-0", "q35-g1": "GPU-1"} {
		model := candidate.Models[id]
		if !slices.Contains(model.Env, "CUDA_VISIBLE_DEVICES="+want) || !model.Unlisted || len(model.Capacities) != 1 {
			t.Fatalf("%s config=%+v", id, model)
		}
	}
	if !strings.Contains(string(plan.newRaw), "other: preserve-me") || !strings.Contains(string(plan.newRaw), "# retain unknown config") {
		t.Fatal("existing comment or unknown key was lost")
	}
	conflict := cfg
	conflict.Selectors = map[string]config.SelectorConfig{"q35-g1": {Strategy: config.SelectorStrategyPin, Targets: []string{"some-model"}}}
	if _, err := m.plan(conflict, raw, RegisterRequest{Name: "q35", Template: "p40", Dir: "cold", Repo: "org/repo", File: "m-Q4.gguf", Ctx: 8192, KVType: "q8_0", GPU: "auto", GPUPools: map[string]string{"GPU-0": "gpu0", "GPU-1": "gpu1"}}); err == nil || !strings.Contains(err.Error(), "already a selector") {
		t.Fatalf("selector collision error=%v", err)
	}
	unchanged, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(unchanged, raw) {
		t.Fatal("failed registration plan changed the config")
	}
}

func TestConvertFixedModelToGPUFitSetMovesAliasesAndGroupOnce(t *testing.T) {
	raw := []byte("# model note\nmodels:\n  q35:\n    cmd: 'llama-server --model /models/q.gguf ${PORT}'\n    aliases: [friendly]\n    capacities: {vram: 8000, ram: 1000}\n    evict_cost: 17\n    custom: keep\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members:\n            - q35\n      capacity:\n        pools: {gpu0: 16000, gpu1: 16000, vram: 24000, ram: 32000}\nother: preserve\n")
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	copies := []GPUModelPlan{{ID: "q35-g0", UUID: "GPU-0", Pool: "gpu0", CapacityMiB: 12000}, {ID: "q35-g1", UUID: "GPU-1", Pool: "gpu1", CapacityMiB: 12000}}
	got, err := convertModelToGPUSet(raw, cfg, "q35", copies)
	if err != nil {
		t.Fatal(err)
	}
	manager := New("", "", nil)
	candidate, err := manager.loadCandidate("", got)
	if err != nil {
		t.Fatalf("converted config invalid: %v\n%s", err, got)
	}
	if _, ok := candidate.Models["q35"]; ok {
		t.Fatal("public model key remains")
	}
	for _, id := range []string{"q35", "friendly"} {
		selector, ok := candidate.Selectors[id]
		if !ok || !slices.Equal(selector.Targets, []string{"q35-g0", "q35-g1"}) {
			t.Fatalf("selector %s=%+v", id, selector)
		}
	}
	for _, id := range []string{"q35-g0", "q35-g1"} {
		copy := candidate.Models[id]
		if !copy.Unlisted || copy.EvictCost != 17 || len(copy.Aliases) != 0 || len(copy.Capacities) != 1 || !strings.Contains(copy.Cmd, "/models/q.gguf") || !slices.Contains(copy.Env, "CUDA_VISIBLE_DEVICES=GPU-"+id[len(id)-1:]) {
			t.Fatalf("copy %s=%+v", id, copy)
		}
	}
	members := fileGroupSpecs(got)["large"].Members
	if !slices.Equal(members, []string{"q35-g0", "q35-g1"}) {
		t.Fatalf("group members=%v", members)
	}
	if !strings.Contains(string(got), "# model note") || !strings.Contains(string(got), "custom: keep") || !strings.Contains(string(got), "other: preserve") {
		t.Fatal("conversion lost comments or unknown keys")
	}
	back, err := convertGPUSetToFixed(got, candidate, "q35")
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := manager.loadCandidate("", back)
	if err != nil {
		t.Fatalf("fixed config invalid: %v\n%s", err, back)
	}
	if _, ok := fixed.Selectors["q35"]; ok {
		t.Fatal("fit selector remains after conversion back")
	}
	if !slices.Contains(fixed.Models["q35"].Aliases, "friendly") || fixed.Models["q35"].Unlisted {
		t.Fatalf("fixed model=%+v", fixed.Models["q35"])
	}
	if _, ok := fixed.Models["q35-g1"]; ok {
		t.Fatal("extra GPU copy remains")
	}
	if members := fileGroupSpecs(back)["large"].Members; !slices.Equal(members, []string{"q35"}) {
		t.Fatalf("fixed group members=%v", members)
	}
}

func TestGPUSetEditRequiresExplicitConfirmationForDivergentCopies(t *testing.T) {
	root := t.TempDir()
	modelPath := filepath.Join(root, "q.gguf")
	if err := os.WriteFile(modelPath, fixtureModel(t), 0o640); err != nil {
		t.Fatal(err)
	}
	cmd := "llama-server --model " + modelPath + " -c 2048 -ctk f16 -ctv f16 ${PORT}"
	raw := []byte(fmt.Sprintf("models:\n  q35-g0:\n    cmd: %s\n    env: [CUDA_VISIBLE_DEVICES=GPU-0]\n    capacities: {gpu0: 1000}\n    unlisted: true\n    ttl: 100\n  q35-g1:\n    cmd: %s\n    env: [CUDA_VISIBLE_DEVICES=GPU-1]\n    capacities: {gpu1: 1000}\n    unlisted: true\n    ttl: 200\nselectors:\n  q35:\n    strategy: fit\n    targets: [q35-g0, q35-g1]\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {gpu0: 24000, gpu1: 24000}\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n", quote(cmd), quote(cmd)))
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if refreshed, e := config.LoadConfig(cfgPath); e == nil {
			m.Attach(refreshed, runtime)
		}
	})
	m.Attach(cfg, runtime)
	response := call(m, "GET", "/api/manager/edit?id=q35", "secret", nil, nil)
	if response.Code != 200 {
		t.Fatalf("GET edit: %d %s", response.Code, response.Body)
	}
	var form editForm
	if err := json.Unmarshal(response.Body.Bytes(), &form); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(form.Divergent, "ttl") {
		t.Fatalf("divergent fields=%v", form.Divergent)
	}
	body := editRequest{ID: "q35", Base: form.Base, Changes: map[string]string{"context": "4096"}}
	response = call(m, "POST", "/api/manager/edit/preview", "secret", body, nil)
	if response.Code != http.StatusConflict {
		t.Fatalf("unconfirmed preview status=%d body=%s", response.Code, response.Body)
	}
	body.ConfirmDivergent = true
	response = call(m, "POST", "/api/manager/edit/preview", "secret", body, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("confirmed preview status=%d body=%s", response.Code, response.Body)
	}
	var review struct {
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &review); err != nil {
		t.Fatal(err)
	}
	body.Preview = review.Preview
	response = call(m, "POST", "/api/manager/edit/apply", "secret", body, nil)
	if response.Code != http.StatusAccepted {
		t.Fatalf("apply status=%d body=%s", response.Code, response.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tasks := m.queue.list()
		if len(tasks) > 0 && tasks[0].State == TaskDone {
			break
		}
		if len(tasks) > 0 && tasks[0].State == TaskFailed {
			t.Fatalf("set edit task failed: %+v", tasks[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	updated, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"q35-g0", "q35-g1"} {
		if _, _, ctx, _ := launchArgs(updated.Models[id].Cmd); ctx != 4096 {
			t.Fatalf("%s context=%d", id, ctx)
		}
	}
	if updated.Models["q35-g0"].UnloadAfter != 100 || updated.Models["q35-g1"].UnloadAfter != 200 {
		t.Fatal("shared edit overwrote divergent TTL values")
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
