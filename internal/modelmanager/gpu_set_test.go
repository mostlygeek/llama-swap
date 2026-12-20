package modelmanager

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
)

func stringPtr(s string) *string { return &s }
func ptrU64(v uint64) *uint64    { return &v }

func TestFitSelector_Availability(t *testing.T) {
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

func TestFitSelector_PreservesOtherYAML(t *testing.T) {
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

func TestGPUCopy_PreservesUnknownYAMLAndValidates(t *testing.T) {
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

func TestFitSelector_RemovesOrphanTargets(t *testing.T) {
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

func TestGPUSet_AutomaticRegistrationUsesDistinctPools(t *testing.T) {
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
	raw := []byte("# retain unknown config\nmacros:\n  server-p40: /bin/llama-server --port ${PORT}\nmodels: {}\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n  dirs: [{id: cold, path: " + quote(modelDir) + "}]\n  templates:\n    p40: {cmd: '${server-p40}', group: large, defaultCtx: 8192, maxCtx: 32768, kvTypes: [q8_0], ttl: 600}\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members: []\n      capacity:\n        pools: {gpu0: 24, gpu1: 24}\nother: preserve-me\n")
	if err := os.WriteFile(cfgPath, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m := New(cfgPath, "", nil)
	m.Attach(cfg, &fakeRuntime{})
	mem0, mem1 := uint64(24<<30), uint64(24<<30)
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
	if candidate.Routing.Router.Settings.Capacity.Pools["gpu0"] != 24 || candidate.Routing.Router.Settings.Capacity.Pools["gpu1"] != 24 {
		t.Fatalf("GiB pool totals changed: %+v", candidate.Routing.Router.Settings.Capacity.Pools)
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
	small := uint64(8 << 30)
	m.SetHardware(&hw.HardwareSnapshot{Accelerators: []hw.Accelerator{
		{Index: 0, Kind: "gpu", UUID: "GPU-0", Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &small}},
		{Index: 1, Kind: "gpu", UUID: "GPU-1", Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &mem1}},
	}})
	if _, err := m.plan(cfg, raw, RegisterRequest{Name: "q36", Template: "p40", Dir: "cold", Repo: "org/repo", File: "m-Q4.gguf", Ctx: 8192, KVType: "q8_0", GPU: "auto", GPUPools: map[string]string{"GPU-0": "gpu0", "GPU-1": "gpu1"}}); err == nil || !strings.Contains(err.Error(), "VRAM") {
		t.Fatalf("non-fitting registration error=%v", err)
	}
	convertCfg := cfg
	convertCfg.Routing.Router.Settings.Capacity.Pools = map[string]int64{"gpu0": 2, "gpu1": 24}
	convertCfg.Models = map[string]config.ModelConfig{"q35": {Cmd: plan.Cmd}}
	if _, err := m.planGPUModels(convertCfg, RegisterRequest{Name: "q35", GPU: "auto", GPUPools: map[string]string{"GPU-0": "gpu0", "GPU-1": "gpu1"}}, modelPath, 8192, "q8_0", 0, plan.Cmd); err == nil || !strings.Contains(err.Error(), "VRAM") {
		t.Fatalf("non-fitting conversion error=%v", err)
	}
}

func TestGPUSet_ConversionMovesAliasesAndGroupOnce(t *testing.T) {
	raw := []byte("# model note\nmodels:\n  q35:\n    cmd: 'llama-server --model /models/q.gguf ${PORT}'\n    aliases: [friendly]\n    capacities: {gpu0: 8000}\n    evict_cost: 17\n    custom: keep\nrouting:\n  router:\n    use: capacity\n    settings:\n      groups:\n        large:\n          members:\n            - q35\n      capacity:\n        pools: {gpu0: 16000, gpu1: 16000, vram: 24000, ram: 32000}\nother: preserve\n")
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

func TestGPUSet_EditRequiresConfirmationForDivergentCopies(t *testing.T) {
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
	m.SetHardware(&hw.HardwareSnapshot{Accelerators: []hw.Accelerator{
		{Index: 0, Kind: "gpu", UUID: "GPU-0", Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: ptrU64(24 << 30)}},
		{Index: 1, Kind: "gpu", UUID: "GPU-1", Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: ptrU64(24 << 30)}},
	}})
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
	var submitted Task
	if err := json.Unmarshal(response.Body.Bytes(), &submitted); err != nil || submitted.ID == "" {
		t.Fatalf("decode accepted edit task: task=%+v err=%v", submitted, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, current := range m.queue.list() {
			if current.ID != submitted.ID { continue }
			submitted = current
			if submitted.State == TaskFailed { t.Fatalf("set edit task failed: %+v", submitted) }
			if submitted.State == TaskDone { break }
		}
		if submitted.State == TaskDone { break }
		time.Sleep(10 * time.Millisecond)
	}
	if submitted.State != TaskDone { t.Fatalf("set edit task did not complete successfully: %+v", submitted) }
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

func TestGPUSet_InferPoolOnlyWhenUnique(t *testing.T) {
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

func TestGPUSet_RealGiBConversionPreservesEnv(t *testing.T) {
	raw := []byte(`# retained
macros:
  server-p40: /bin/llama-server --port ${PORT}
models:
  q35:
    cmd: '${server-p40} --model /tmp/q.gguf -c 8192 ${PORT}'
    env:
      - CUDA_VISIBLE_DEVICES=GPU-0 # source GPU assignment
      - OMP_NUM_THREADS=8 # keep env comment
    capacities: {gpu1: 19}
    evict_cost: 0
    ttl: 600
    # keep model comment
  other:
    cmd: '${server-p40} --model /tmp/other.gguf ${PORT}'
    env: [CUDA_VISIBLE_DEVICES=GPU-1, OPENBLAS_NUM_THREADS=4]
    capacities: {gpu0: 20}
    ttl: 120
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools: {gpu0: 24, gpu1: 24}
`)
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	copies := []GPUModelPlan{{ID: "q35-g0", UUID: "GPU-0", Pool: "gpu1", CapacityMiB: 19456, PoolScale: 1024}, {ID: "q35-g1", UUID: "GPU-1", Pool: "gpu0", CapacityMiB: 19456, PoolScale: 1024}}
	converted, err := convertModelToGPUSet(raw, cfg, "q35", copies)
	if err != nil {
		t.Fatal(err)
	}
	manager := New("", "", nil)
	candidate, err := manager.loadCandidate("", converted)
	if err != nil {
		t.Fatalf("GiB pools failed candidate validation: %v\n%s", err, converted)
	}
	if candidate.Routing.Router.Settings.Capacity.Pools["gpu0"] != 24 || candidate.Routing.Router.Settings.Capacity.Pools["gpu1"] != 24 {
		t.Fatalf("pool totals changed units or values: %+v", candidate.Routing.Router.Settings.Capacity.Pools)
	}
	for _, id := range []string{"q35-g0", "q35-g1"} {
		model := candidate.Models[id]
		if model.Capacities["gpu0"] != 19 && model.Capacities["gpu1"] != 19 {
			t.Fatalf("%s did not inherit measured 19 GiB: %+v", id, model.Capacities)
		}
		if !slices.Contains(model.Env, "OMP_NUM_THREADS=8") {
			t.Fatalf("%s lost sibling env: %v", id, model.Env)
		}
	}
	back, err := convertGPUSetToFixed(converted, candidate, "q35")
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := manager.loadCandidate("", back)
	if err != nil {
		t.Fatalf("round-trip config invalid: %v\n%s", err, back)
	}
	if !slices.Contains(fixed.Models["q35"].Env, "OMP_NUM_THREADS=8") || fixed.Models["q35"].Capacities["gpu1"] != 19 || fixed.Models["q35"].UnloadAfter != 600 {
		t.Fatalf("round-trip changed model: %+v", fixed.Models["q35"])
	}
	if !slices.Contains(fixed.Models["q35"].Env, "CUDA_VISIBLE_DEVICES=GPU-0") || fixed.Models["other"].Capacities["gpu0"] != 20 || fixed.Models["other"].UnloadAfter != 120 {
		t.Fatalf("non-target model or original env changed: q=%+v other=%+v", fixed.Models["q35"], fixed.Models["other"])
	}
	if !strings.Contains(string(back), "keep env comment") {
		t.Fatal("environment comment was lost")
	}
	if !strings.Contains(string(back), "${server-p40}") {
		t.Fatal("launch macro was lost")
	}
	if !reflect.DeepEqual(fixed.Models, cfg.Models) || !reflect.DeepEqual(fixed.Selectors, cfg.Selectors) || !reflect.DeepEqual(fixed.Routing, cfg.Routing) {
		t.Fatalf("auto-to-fixed changed effective configuration\nfixed models=%+v\noriginal=%+v", fixed.Models, cfg.Models)
	}
	if !strings.Contains(string(converted), "evict_cost: 0") {
		t.Fatal("explicit evict_cost: 0 was dropped during conversion")
	}
}

func TestGPUSet_ConversionPreservesPoolUnits(t *testing.T) {
	raw := []byte(`# hand-maintained header
models:
  q35:
    cmd: |
      llama-server --model /models/q35.gguf --port ${PORT}
    env:
      - CUDA_VISIBLE_DEVICES=GPU-0 # source device
      - OMP_NUM_THREADS=8
    capacities: {gpu0: 19}
    ttl: 600
    # target comment
  other:
    cmd: "llama-server --model /models/other.gguf\n--port ${PORT}"
    env: [CUDA_VISIBLE_DEVICES=GPU-2, OMP_NUM_THREADS=4]
    capacities: {gpu1: 7}
    evict_cost: 5
selectors:
  keep:
    strategy: pin
    targets: [other]
routing:
  router:
    use: capacity
    settings:
      groups:
        g:
          members:
            - q35
            - other
      capacity:
        pools: {gpu0: 24, gpu1: 24}
`)
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	converted, err := convertModelToGPUSet(raw, cfg, "q35", []GPUModelPlan{
		{ID: "q35-g0", UUID: "GPU-0", Pool: "gpu0", CapacityMiB: 19456, PoolScale: 1024},
		{ID: "q35-g1", UUID: "GPU-1", Pool: "gpu1", CapacityMiB: 19456, PoolScale: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, unchanged := range []string{
		"  other:\n    cmd: \"llama-server --model /models/other.gguf\\n--port ${PORT}\"\n    env: [CUDA_VISIBLE_DEVICES=GPU-2, OMP_NUM_THREADS=4]\n    capacities: {gpu1: 7}\n    evict_cost: 5\n",
		"pools: {gpu0: 24, gpu1: 24}",
		"  keep:\n    strategy: pin\n    targets: [other]",
	} {
		if !bytes.Contains(converted, []byte(unchanged)) {
			t.Fatalf("conversion changed or lost untouched YAML fragment %q:\n%s", unchanged, converted)
		}
	}
	if !strings.Contains(string(converted), "capacities: {gpu0: 19}") || !strings.Contains(string(converted), "capacities: {gpu1: 19}") {
		t.Fatalf("measured GiB capacity was not preserved: %s", converted)
	}
	stripReviewedSections := func(text string, modelIDs ...string) string {
		removeModel := map[string]bool{}
		for _, id := range modelIDs {
			removeModel[id] = true
		}
		var kept []string
		lines := strings.SplitAfter(text, "\n")
		inModels, skippingModel, skippingSelectors := false, false, false
		membersIndent := -1
		for _, line := range lines {
			trim := strings.TrimSpace(line)
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if indent == 0 {
				if strings.HasPrefix(line, "selectors:") {
					skippingSelectors = true
					continue
				}
				if skippingSelectors {
					skippingSelectors = false
				}
				if strings.HasPrefix(line, "models:") {
					inModels = true
				}
				if !strings.HasPrefix(line, "models:") && inModels && trim != "" && !strings.HasPrefix(trim, "#") {
					inModels = false
				}
			}
			if skippingSelectors {
				continue
			}
			if membersIndent >= 0 {
				if trim == "" || strings.HasPrefix(trim, "#") || indent > membersIndent {
					continue
				}
				membersIndent = -1
			}
			if strings.HasPrefix(trim, "members:") {
				membersIndent = indent
				continue
			}
			modelKey := strings.Trim(strings.TrimSuffix(trim, ":"), "\"'")
			if inModels && indent == 2 && strings.HasSuffix(trim, ":") && removeModel[modelKey] {
				skippingModel = true
				continue
			}
			if skippingModel {
				if trim == "" || strings.HasPrefix(trim, "#") || indent > 2 {
					continue
				}
				skippingModel = false
			}
			kept = append(kept, line)
		}
		return strings.Join(kept, "")
	}
	if got, want := stripReviewedSections(string(converted), "q35-g0", "q35-g1"), stripReviewedSections(string(raw), "q35"); got != want {
		t.Fatalf("bytes outside model/selector/group.members changed\nwant:\n%s\ngot:\n%s", want, got)
	}
	if strings.Contains(string(converted), "evict_cost: 0") {
		t.Fatalf("conversion added evict_cost to a model which had none:\n%s", converted)
	}
	manager := New("", "", nil)
	candidate, err := manager.loadCandidate("", converted)
	if err != nil {
		t.Fatalf("converted candidate invalid: %v", err)
	}
	back, err := convertGPUSetToFixed(converted, candidate, "q35")
	if err != nil {
		t.Fatal(err)
	}
	fixed, err := manager.loadCandidate("", back)
	if err != nil {
		t.Fatalf("fixed candidate invalid: %v", err)
	}
	if !reflect.DeepEqual(fixed.Models, cfg.Models) || !reflect.DeepEqual(fixed.Selectors, cfg.Selectors) || !reflect.DeepEqual(fixed.Routing, cfg.Routing) {
		t.Fatalf("round-trip changed loaded config\nfixed=%+v\noriginal=%+v", fixed.Models, cfg.Models)
	}
}

func TestGPUSet_ReplaceGPUEnvPreservesOtherBytes(t *testing.T) {
	for _, raw := range []string{
		"models:\n  q:\n    cmd: |\n      llama-server --model /models/q.gguf\n    env: [CUDA_VISIBLE_DEVICES=GPU-0, OMP_NUM_THREADS=8] # inline\nother: keep\n",
		"models:\n  q:\n    cmd: |\n      llama-server --model /models/q.gguf\n    env:\n      - CUDA_VISIBLE_DEVICES=GPU-0 # gpu\n      - OMP_NUM_THREADS=8 # threads\nother: keep\n",
		"models:\n  q:\n    cmd: |\n      llama-server --model /models/q.gguf\n    env:\n        - CUDA_VISIBLE_DEVICES=GPU-0 # gpu\n        - OMP_NUM_THREADS=8 # threads\nother: keep\n",
	} {
		want := strings.Replace(raw, "CUDA_VISIBLE_DEVICES=GPU-0", "CUDA_VISIBLE_DEVICES=GPU-1", 1)
		got, err := replaceModelGPUEnv([]byte(raw), "q", "GPU-1")
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("non-target YAML bytes changed\nwant:\n%s\ngot:\n%s", want, got)
		}
	}
}

func TestGPUSet_PreviewDiffContainsSeparateChunks(t *testing.T) {
	before := []byte("first\nold-a\nkeep-1\nkeep-2\nkeep-3\nkeep-4\nkeep-5\nkeep-6\nkeep-7\nkeep-8\nkeep-9\nkeep-10\nold-b\nlast\n")
	after := []byte("first\nnew-a\nkeep-1\nkeep-2\nkeep-3\nkeep-4\nkeep-5\nkeep-6\nkeep-7\nkeep-8\nkeep-9\nkeep-10\nnew-b\nlast\n")
	diff := configDiff(before, after)
	if strings.Contains(diff, "keep-6") || strings.Count(diff, "@@") < 2 {
		t.Fatalf("diff should show two compact hunks only:\n%s", diff)
	}
}

func TestGPUSet_DiffAlignsRepeatedLines(t *testing.T) {
	var before, after strings.Builder
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&before, "model-%03d:\n  env:\n    - --jinja\n\n", i)
		value := "    - --jinja"
		if i%7 == 3 {
			value += " --gpu-layers 99"
		}
		fmt.Fprintf(&after, "model-%03d:\n  env:\n%s\n\n", i, value)
	}
	diff := configDiff([]byte(before.String()), []byte(after.String()))
	removed, added := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(diff, "\n") {
		if len(line) == 0 {
			continue
		}
		if line[0] == '-' && !strings.HasPrefix(line, "---") {
			removed[line[1:]] = true
		}
		if line[0] == '+' && !strings.HasPrefix(line, "+++") {
			added[line[1:]] = true
		}
	}
	for line := range removed {
		if added[line] {
			t.Fatalf("unchanged repeated line emitted as deletion and addition: %q\n%s", line, diff)
		}
	}
	reconstructed, err := applyConfigDiffForTest([]byte(before.String()), diff)
	if err != nil {
		t.Fatal(err)
	}
	if reconstructed.String() != after.String() {
		t.Fatalf("applying diff did not reproduce target\nwant=%q\ngot=%q\ndiff:\n%s", after.String(), reconstructed.String(), diff)
	}
}

func applyConfigDiffForTest(before []byte, diff string) (*bytes.Buffer, error) {
	original := strings.Split(strings.TrimSuffix(string(before), "\n"), "\n")
	var result bytes.Buffer
	oldAt := 0
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")
	for i := 0; i < len(lines); {
		line := lines[i]
		if !strings.HasPrefix(line, "@@ ") {
			i++
			continue
		}
		var oldStart, oldCount, newStart, newCount int
		if _, err := fmt.Sscanf(line, "@@ -%d,%d +%d,%d @@", &oldStart, &oldCount, &newStart, &newCount); err != nil {
			return nil, fmt.Errorf("parse hunk header %q: %w", line, err)
		}
		_ = oldCount
		_ = newStart
		_ = newCount
		for oldAt < oldStart-1 {
			result.WriteString(original[oldAt] + "\n")
			oldAt++
		}
		i++
		for i < len(lines) && !strings.HasPrefix(lines[i], "@@ ") {
			entry := lines[i]
			if entry == "" {
				i++
				continue
			}
			switch entry[0] {
			case ' ':
				if oldAt >= len(original) || original[oldAt] != entry[1:] {
					return nil, fmt.Errorf("context mismatch at old line %d", oldAt+1)
				}
				result.WriteString(entry[1:] + "\n")
				oldAt++
			case '-':
				if oldAt >= len(original) || original[oldAt] != entry[1:] {
					return nil, fmt.Errorf("deletion mismatch at old line %d", oldAt+1)
				}
				oldAt++
			case '+':
				result.WriteString(entry[1:] + "\n")
			}
			i++
		}
	}
	for oldAt < len(original) {
		result.WriteString(original[oldAt] + "\n")
		oldAt++
	}
	return &result, nil
}

func TestGPUSet_CapacityUnitsInferMiBAndGiB(t *testing.T) {
	vram := int64(24576)
	devices := []detectedGPU{{UUID: "GPU-0", VRAMMiB: vram}}
	cfg := config.Config{}
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"gib": 24, "mib": 24000, "bad": 100}}
	for pool, want := range map[string]int64{"gib": 1024, "mib": 1} {
		got, err := capacityPoolScale(cfg, pool, "GPU-0", devices)
		if err != nil || got != want {
			t.Fatalf("pool %s scale=%d err=%v want %d", pool, got, err, want)
		}
	}
	if _, err := capacityPoolScale(cfg, "bad", "GPU-0", devices); err == nil || !strings.Contains(err.Error(), "set the pool capacity explicitly") {
		t.Fatalf("unknown units error=%v", err)
	}
}

func TestGPUSet_CapacityPoolUnitsPreserveScale(t *testing.T) {
	for _, tc := range []struct{ mib, scale, want int64 }{
		{19456, 1024, 19}, {19457, 1024, 20}, {19456, 1, 19456},
	} {
		got, err := capacityPoolUnits(tc.mib, tc.scale)
		if err != nil || got != tc.want {
			t.Fatalf("capacityPoolUnits(%d, %d) = %d, %v; want %d", tc.mib, tc.scale, got, err, tc.want)
		}
	}
}

func TestGPUSet_CapacityFitRejectsOverflow(t *testing.T) {
	if err := validateGPUCapacityFits("copy", "GPU-0", "gpu0", 19000, 16384, 24, 1024); err == nil || !strings.Contains(err.Error(), "VRAM") {
		t.Fatalf("GPU overflow error=%v", err)
	}
	if err := validateGPUCapacityFits("copy", "GPU-0", "gpu0", 25000, 32768, 24, 1024); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Fatalf("pool overflow error=%v", err)
	}
}

func TestGPUSet_ConversionRejectsMultiplePools(t *testing.T) {
	raw := []byte("models:\n  q: {cmd: 'echo ${PORT}', capacities: {gpu0: 10, gpu1: 20}}\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {gpu0: 24, gpu1: 24}\n")
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, err = convertModelToGPUSet(raw, cfg, "q", []GPUModelPlan{{ID: "q-g0", UUID: "GPU-0", Pool: "gpu0", PoolScale: 1024, CapacityMiB: 10}})
	if err == nil || !strings.Contains(err.Error(), "span multiple pools") {
		t.Fatalf("multi-pool conversion error=%v", err)
	}
}

func TestGPUSet_ConversionRequiresReviewedFingerprint(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	raw := []byte("models:\n  q35-g0:\n    cmd: 'echo ${PORT}'\n    env: [CUDA_VISIBLE_DEVICES=GPU-0, OMP_NUM_THREADS=8]\n    capacities: {gpu0: 1000}\n    unlisted: true\n  q35-g1:\n    cmd: 'echo ${PORT}'\n    env: [CUDA_VISIBLE_DEVICES=GPU-1, OMP_NUM_THREADS=8]\n    capacities: {gpu1: 1000}\n    unlisted: true\nselectors:\n  q35:\n    strategy: fit\n    targets: [q35-g0, q35-g1]\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {gpu0: 24576, gpu1: 24576}\nmodelManager:\n  enabled: true\n  apiKeys: [secret]\n")
	if err := os.WriteFile(path, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	runtime := &fakeRuntime{}
	m.Attach(cfg, runtime)
	m.reload = func() {
		updated, err := config.LoadConfig(path)
		if err == nil {
			m.Attach(updated, runtime)
		}
	}
	request := map[string]any{"id": "q35", "mode": "fixed", "stage": "preview"}
	w := call(m, "POST", "/api/manager/gpu-set/convert", "secret", request, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", w.Code, w.Body)
	}
	var preview struct{ Diff, ConfigSHA, PlanSHA string }
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.Diff, "selectors") || preview.ConfigSHA == "" || preview.PlanSHA == "" {
		t.Fatalf("preview incomplete: %+v", preview)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(unchanged, raw) {
		t.Fatal("preview wrote config")
	}
	apply := map[string]any{"id": "q35", "mode": "fixed", "stage": "apply", "configSha": preview.ConfigSHA, "planSha": "wrong"}
	w = call(m, "POST", "/api/manager/gpu-set/convert", "secret", apply, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("stale apply status=%d body=%s", w.Code, w.Body)
	}
	unchanged, err = os.ReadFile(path)
	if err != nil || !bytes.Equal(unchanged, raw) {
		t.Fatal("rejected apply wrote config")
	}
	apply["planSha"] = preview.PlanSHA
	w = call(m, "POST", "/api/manager/gpu-set/convert", "secret", apply, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("reviewed apply status=%d body=%s", w.Code, w.Body)
	}
	var submitted Task
	if err := json.Unmarshal(w.Body.Bytes(), &submitted); err != nil || submitted.ID == "" {
		t.Fatalf("decode accepted conversion task: task=%+v err=%v", submitted, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var found bool
		for _, current := range m.queue.list() {
			if current.ID == submitted.ID {
				submitted, found = current, true
				break
			}
		}
		if found && submitted.State != TaskQueued && submitted.State != TaskRunning {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if submitted.State != TaskDone {
		t.Fatalf("conversion task did not complete successfully: %+v", submitted)
	}
}

func TestGPUSet_StatusUsesDetectedGPUUnits(t *testing.T) {
	raw := []byte("models:\n  q-g0: {cmd: 'echo ${PORT}', env: [CUDA_VISIBLE_DEVICES=GPU-0], capacities: {gpu0: 19}}\nselectors:\n  q: {strategy: fit, targets: [q-g0]}\nrouting:\n  router: {use: capacity, settings: {capacity: {pools: {gpu0: 24}}}}\n")
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	devices := []detectedGPU{{Index: 0, UUID: "GPU-0", Name: "P40", VRAMMiB: 24576}}
	sets, _ := gpuSetsStatus(cfg, nil, devices)
	if len(sets) != 1 || !sets[0].Copies[0].Fits {
		t.Fatalf("19 GiB copy status=%+v", sets)
	}
	cfg.Models["q-g0"].Capacities["gpu0"] = 25
	sets, _ = gpuSetsStatus(cfg, nil, devices)
	if sets[0].Copies[0].Fits {
		t.Fatalf("25 GiB copy incorrectly fits: %+v", sets[0].Copies[0])
	}
}
