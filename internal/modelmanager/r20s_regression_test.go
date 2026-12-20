package modelmanager

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
)

type r20SHeaderSummary struct {
	Name      string         `json:"name"`
	Arch      string         `json:"arch"`
	Meta      map[string]any `json:"meta"`
	Total     int64          `json:"totalBytes"`
	Token     int64          `json:"tokenEmbeddingBytes"`
	Output    bool           `json:"hasOutput"`
	InputType uint32         `json:"inputType"`
	InputNe0  int64          `json:"inputNe0"`
}

func TestPlacementSchedulerKeepsMarginForTwoModels(t *testing.T) {
	const gib = int64(1 << 30)
	snapshot := scheduler.Snapshot{
		GPUs: []scheduler.GPU{{UUID: "gpu-0", Rank: 0, Capacity: 24 * gib, Margin: gib}},
		Instances: []scheduler.Instance{{
			Key: "first", LogicalID: "first-model", Signature: scheduler.ProcessSignature{Weights: "model.gguf", Quantization: "q4", Backend: "cuda", Context: 4096},
			State: scheduler.InstanceReady, Vector: []int64{21 * gib}, Active: 1,
		}},
	}
	decision := (scheduler.PhysicalPlanner{EvictionPolicy: "lru"}).Plan(time.Now(), snapshot,
		scheduler.Request{LogicalID: "second-model", Signature: scheduler.ProcessSignature{Weights: "second.gguf", Quantization: "q4", Backend: "cuda", Context: 4096}, Single: 3 * gib})
	if decision.Action == scheduler.ActionLoad {
		t.Fatalf("loaded 21 GiB and 3 GiB models into a 24 GiB GPU with 1 GiB reserved: %+v", decision)
	}
}

func TestPlacementContextTableFromRealGGUFHeaders(t *testing.T) {
	// This compact fixture retains the estimator's metadata and weight totals
	// parsed from the ten real GGUF headers supplied for the R20S review.
	data, err := os.ReadFile("testdata/r20s-real-header-summary.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows []r20SHeaderSummary
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 || len(data) >= 1<<20 {
		t.Fatalf("fixture has %d model summaries and %d bytes; want ten summaries under 1 MiB", len(rows), len(data))
	}
	cfg := config.Config{}
	cfg.Routing.Router.Use = "capacity"
	cfg.Routing.Router.Settings.Capacity = &config.CapacityConfig{Placement: &config.PlacementConfig{GPUs: []config.PlacementGPU{{UUID: "GPU-11111111-1111-1111-1111-111111111111", CapacityMiB: 24576, MarginMiB: 512}}}}
	manager := New("", "", nil)
	t.Log("GGUF model | total context | per request | VRAM MiB | reservation MiB")
	for _, row := range rows {
		if values, ok := row.Meta[row.Arch+".attention.head_count_kv"].([]any); ok {
			converted := make([]int64, len(values))
			for i, value := range values {
				converted[i] = toInt64(value)
			}
			row.Meta[row.Arch+".attention.head_count_kv"] = converted
		}
		head := &ggufHeader{Arch: row.Arch, Meta: row.Meta, Tensors: []ggufTensor{
			{Name: "blk.0.attn_q.weight", Size: row.Total - row.Token},
			{Name: "token_embd.weight", Size: row.Token, Type: row.InputType, Ne0: row.InputNe0},
		}}
		if row.Output {
			head.Tensors = append(head.Tensors, ggufTensor{Name: "output.weight", Size: 1})
		}
		maxPerRequest := int(metaInt(row.Meta, row.Arch+".context_length"))
		if maxPerRequest > 262144 {
			maxPerRequest = 262144
		}
		cmd := "llama-server -ngl all -np 2 -ctk q8_0 -ctv q8_0 --spec-type draft-mtp --spec-draft-n-max 2 -b 1024 -ub 512"
		ctx, err := manager.chooseContext(cfg, cfg.ModelManager, "", maxPerRequest, []*ggufHeader{head}, 0, "q8_0", cmd, "gpu", 0)
		if err != nil {
			t.Fatalf("%s: %v", row.Name, err)
		}
		e, err := estimate([]*ggufHeader{head}, 0, ctx, "q8_0", 24, 128, cmd)
		if err != nil {
			t.Fatalf("%s estimate: %v", row.Name, err)
		}
		cost := placementReservationMiB(e.VRAMGiB*1024, 512)
		usable := int64(placementVRAMBudget(cfg, "", 0) * 1024)
		if cost > usable || ctx%2 != 0 || ctx > maxPerRequest*2 {
			t.Fatalf("%s: context=%d estimate=%.1f GiB reservation=%d MiB", row.Name, ctx, e.VRAMGiB, cost)
		}
		t.Logf("%s | %d | %d | %.0f | %d", row.Name, ctx, ctx/2, math.Ceil(e.VRAMGiB*1024), cost)
		if row.Name == "Qwen3.6-35B-A3B-MTP-UD-IQ4_XS.gguf" {
			if ctx != 393216 {
				t.Fatalf("35B context=%d, want 393216 total (196608 per request × 2)", ctx)
			}
			for _, reason := range e.Reasons {
				if strings.Contains(reason, "larger than the training context") {
					t.Fatalf("35B per-request context incorrectly compared as total context: %q", reason)
				}
			}
		}
	}
}
