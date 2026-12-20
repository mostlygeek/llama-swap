package modelmanager

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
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
		if row.Name == "Qwen3.6-35B-A3B-MTP-UD-IQ4_XS.gguf" {
			maxPerRequest = 196608
		}
		cmd := "llama-server -ngl all -np 2"
		ctx, err := manager.chooseContext(cfg, cfg.ModelManager, "", maxPerRequest, []*ggufHeader{head}, 0, "q8_0", cmd, "manual", 0)
		if err != nil {
			t.Fatalf("%s: %v", row.Name, err)
		}
		e, err := estimate([]*ggufHeader{head}, 0, ctx, "q8_0", 24, 128, cmd)
		if err != nil {
			t.Fatalf("%s estimate: %v", row.Name, err)
		}
		cost := placementReservationMiB(e.VRAMGiB*1024, 512)
		if cost > 24576 || ctx%2 != 0 || ctx > maxPerRequest*2 {
			t.Fatalf("%s: context=%d estimate=%.1f GiB reservation=%d MiB", row.Name, ctx, e.VRAMGiB, cost)
		}
		t.Logf("%s | %d | %d | %.0f | %d", row.Name, ctx, ctx/2, math.Ceil(e.VRAMGiB*1024), cost)
		if row.Name == "Qwen3.6-35B-A3B-MTP-UD-IQ4_XS.gguf" {
			if ctx < 393216 {
				t.Fatalf("35B context %d is below 393216", ctx)
			}
			for _, reason := range e.Reasons {
				if strings.Contains(reason, "larger than the training context") {
					t.Fatalf("35B per-request context incorrectly compared as total context: %q", reason)
				}
			}
		}
	}
}
