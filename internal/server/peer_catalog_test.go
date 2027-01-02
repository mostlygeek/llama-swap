package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServer_PeerCatalogModelsInListings(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  kitchen:
    proxy: http://kitchen.invalid
    models:
      - static
      - add .*
`))
	require.NoError(t, err)
	cfg.SetDiscoveredPeerModels("kitchen", []config.DiscoveredPeerModel{
		{ID: "qwen", Record: map[string]any{
			"id":             "qwen",
			"name":           "Qwen 3",
			"description":    "a model",
			"context_length": float64(32768),
			"owned_by":       "kitchen-owner",
			"status":         map[string]any{"value": "loaded"},
			"meta": map[string]any{
				"llamaswap": map[string]any{"type": "model", "modelID": "qwen", "family": "qwen"},
			},
		}},
	})

	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[string]modelRecord)
	for _, rec := range resp.Data {
		byID[rec.ID] = rec
	}

	require.Contains(t, byID, "kitchen/static")
	assert.Equal(t, "kitchen: static", byID["kitchen/static"].Name)

	rec, ok := byID["kitchen/qwen"]
	require.True(t, ok, "discovered model listed: %v", byID)
	assert.Equal(t, "kitchen: Qwen 3", rec.Name)
	assert.Equal(t, "a model", rec.Description)
	assert.Equal(t, 32768, rec.ContextLength)
	assert.Equal(t, 32768, rec.ContextWindow)
	assert.Equal(t, "kitchen-owner", rec.OwnedBy)
	assert.Nil(t, rec.Status)
	assert.Equal(t, map[string]any{"type": "peer", "peerID": "kitchen", "family": "qwen"}, rec.Meta["llamaswap"])

	var status *apiModel
	for _, m := range s.modelStatus() {
		if m.Id == "kitchen/qwen" {
			status = &m
		}
	}
	require.NotNil(t, status)
	assert.Equal(t, "kitchen", status.PeerID)
	assert.Equal(t, "Qwen 3", status.Name)
	assert.Equal(t, 32768, status.ContextLength)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/peers", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `[{"id":"kitchen","models":2}]`, w.Body.String())
}

func TestServer_PeerCatalogCapabilityNames(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		names                    []any
		vision, tools, reasoning bool
	}{
		{"FastFlowLM", []any{"completion", "vision", "tools", "thinking"}, true, true, true},
		{"reasoning only", []any{"reasoning"}, false, false, true},
		{"tools only", []any{"tools", "tools"}, false, true, false},
		{"unknown", []any{"future"}, false, false, false},
		{"empty", []any{}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := map[string]any{
				"id": "m", "name": "Example", "description": "peer model",
				"owned_by": "FastFlowLM", "context_length": float64(8192),
				"capabilities": tc.names, "supported_parameters": []any{"temperature", "tools"},
				"meta": map[string]any{"label": "keep"},
			}
			got, ok := peerCatalogRecord("kitchen/m", "kitchen", "m", record, 123)
			require.True(t, ok)
			assert.Equal(t, "kitchen: Example", got.Name)
			assert.Equal(t, "peer model", got.Description)
			assert.Equal(t, 8192, got.ContextWindow)
			assert.Equal(t, "keep", got.Meta["label"])
			assert.Equal(t, tc.vision, got.Capabilities["vision"] == true)
			assert.Equal(t, tc.tools, got.Capabilities["function_calling"] == true)
			assert.Equal(t, tc.reasoning, got.Reasoning != nil)
			want := []string{"temperature", "tools"}
			if tc.tools {
				want = append(want, "tool_choice")
			}
			if tc.reasoning {
				want = append(want, "reasoning", "reasoning_effort")
			}
			assert.Equal(t, want, got.SupportedParameters)
			assert.Equal(t, tc.names, record["capabilities"], "keep the peer snapshot intact")
		})
	}
}

func TestServer_PeerCatalogPropagatesReasoning(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  openrouter:
    proxy: http://openrouter.invalid
    models: [add .*]
  vercel:
    proxy: http://vercel.invalid
    models: [add .*]
  upstream:
    proxy: http://upstream.invalid
    models: [add .*]
  neuralwatt:
    proxy: http://neuralwatt.invalid
    models: [add .*]
`))
	require.NoError(t, err)
	cfg.SetDiscoveredPeerModels("openrouter", []config.DiscoveredPeerModel{{
		ID: "or-model",
		Record: map[string]any{
			"id": "or-model",
			"reasoning": map[string]any{
				"mandatory":         false,
				"default_enabled":   true,
				"default_effort":    "high",
				"supported_efforts": []any{"low", "medium", "high"},
			},
			"reasoning_default":    "high",
			"supported_parameters": []any{"reasoning", "tools"},
		},
	}})
	cfg.SetDiscoveredPeerModels("vercel", []config.DiscoveredPeerModel{{
		ID: "vercel-model",
		Record: map[string]any{
			"id":   "vercel-model",
			"tags": []any{"reasoning"},
			"reasoning_options": []any{
				map[string]any{"type": "effort", "values": []any{"low", "high"}},
			},
		},
	}})
	cfg.SetDiscoveredPeerModels("upstream", []config.DiscoveredPeerModel{{
		ID: "upstream-model",
		Record: map[string]any{
			"id": "upstream-model",
			"capabilities": map[string]any{
				"effort": map[string]any{
					"supported": true,
					"low":       map[string]any{"supported": true},
					"medium":    map[string]any{"supported": true},
					"high":      map[string]any{"supported": true},
					"max":       map[string]any{"supported": false},
					"xhigh":     map[string]any{"supported": false},
				},
				"thinking": map[string]any{"supported": true},
			},
		},
	}})
	cfg.SetDiscoveredPeerModels("neuralwatt", []config.DiscoveredPeerModel{{
		ID: "deepseek-v4.1-flash",
		Record: map[string]any{
			"id": "deepseek-v4.1-flash",
			"metadata": map[string]any{
				"capabilities": map[string]any{
					"reasoning":        true,
					"reasoning_effort": true,
				},
				"reasoning": map[string]any{
					"mandatory":         false,
					"default_enabled":   true,
					"default_effort":    "high",
					"supported_efforts": []any{"max", "xhigh", "high", "low", "none"},
					"accepted_efforts":  []any{"max", "xhigh", "high", "medium", "low", "minimal", "none"},
				},
			},
		},
	}})

	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[string]modelRecord)
	for _, rec := range resp.Data {
		byID[rec.ID] = rec
	}

	for _, tc := range []struct {
		id        string
		want      []string
		mandatory bool
		disabled  bool
	}{
		{"openrouter/or-model", []string{"low", "medium", "high"}, false, true},
		{"vercel/vercel-model", []string{"low", "high"}, false, true},
		{"upstream/upstream-model", []string{"low", "medium", "high"}, false, true},
		{"neuralwatt/deepseek-v4.1-flash", []string{"max", "xhigh", "high", "low", "none"}, false, true},
	} {
		rec := byID[tc.id]
		require.NotNil(t, rec.Reasoning, tc.id)
		assert.Equal(t, tc.mandatory, rec.Reasoning.Mandatory, tc.id)
		assert.Equal(t, tc.want, rec.Reasoning.SupportedEfforts, tc.id)
		assert.NotContains(t, rec.Capabilities, "reasoning", tc.id)
		effort, ok := rec.Capabilities["effort"].(map[string]any)
		require.True(t, ok, tc.id)
		assert.Equal(t, true, effort["supported"], tc.id)
		thinking, ok := rec.Capabilities["thinking"].(map[string]any)
		require.True(t, ok, tc.id)
		types, ok := thinking["types"].(map[string]any)
		require.True(t, ok, tc.id)
		disabled, ok := types["disabled"].(map[string]any)
		require.True(t, ok, tc.id)
		assert.Equal(t, tc.disabled, disabled["supported"], tc.id)
		assert.NotEmpty(t, rec.ReasoningOptions, tc.id)
		assert.Contains(t, rec.Tags, "reasoning", tc.id)
		ls, ok := rec.Meta["llamaswap"].(map[string]any)
		require.True(t, ok, tc.id)
		rm, ok := ls["reasoning"].(map[string]any)
		require.True(t, ok, tc.id)
		assert.Equal(t, true, rm["supported"], tc.id)
		assert.NotContains(t, rm, "default", tc.id)
		assert.NotContains(t, ls, "reasoning_efforts", tc.id)
	}
}

func TestServer_PeerCatalogContextLength(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  kitchen:
    proxy: http://kitchen.invalid
    models: [add .*]
`))
	require.NoError(t, err)
	cases := []struct {
		id             string
		record         map[string]any
		length, window int
	}{
		{"vllm", map[string]any{"max_model_len": float64(40960)}, 40960, 40960},
		{"yamz", map[string]any{"max_context": float64(262144)}, 262144, 262144},
		{"llama", map[string]any{"meta": map[string]any{"n_ctx": float64(16384), "n_ctx_train": float64(262144)}}, 16384, 16384},
		{"training", map[string]any{"meta": map[string]any{"n_ctx_train": float64(262144)}}, 0, 0},
		{"window", map[string]any{"context_window": float64(8192)}, 8192, 8192},
		{"explicit", map[string]any{"context_length": float64(4096), "context_window": float64(8192), "max_model_len": float64(32768)}, 4096, 8192},
		{"invalid", map[string]any{"max_model_len": -1.0, "max_context": 42.5, "meta": map[string]any{"n_ctx": "1024"}}, 0, 0},
	}
	var models []config.DiscoveredPeerModel
	for _, tc := range cases {
		tc.record["id"] = tc.id
		models = append(models, config.DiscoveredPeerModel{ID: tc.id, Record: tc.record})
	}
	cfg.SetDiscoveredPeerModels("kitchen", models)
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := map[string]modelRecord{}
	for _, rec := range resp.Data {
		byID[rec.ID] = rec
	}
	status := map[string]int{}
	for _, m := range s.modelStatus() {
		status[m.Id] = m.ContextLength
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			id := "kitchen/" + tc.id
			require.Contains(t, byID, id)
			require.Contains(t, status, id)
			assert.Equal(t, tc.length, byID[id].ContextLength)
			assert.Equal(t, tc.window, byID[id].ContextWindow)
			assert.Equal(t, tc.length, status[id])
		})
	}
}

func TestServer_PeerCatalogEffortLists(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fields string
		want   []string
	}{
		{"top level", `{"reasoning_efforts":["none","light","deep","xhigh"]}`, []string{"none", "light", "deep", "xhigh"}},
		{"camel case", `{"capabilities":{"reasoningEfforts":[" low ","low","",7,"deep"]}}`, []string{"low", "deep"}},
		{"levels", `{"capabilities":{"reasoning_effort_levels":["low","medium"]}}`, []string{"low", "medium"}},
		{"supported", `{"capabilities":{"reasoning":true,"efforts":["custom","high"]}}`, []string{"custom", "high"}},
		{"unrelated", `{"capabilities":{"efforts":["auto"]}}`, nil},
		{"empty", `{"reasoning_efforts":[null,false,3," "]}`, nil},
		{"existing", `{"reasoning":{"supported_efforts":["high"]},"reasoning_efforts":["low"]}`, []string{"high"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.fields), &record))
			got, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.JSONEq(t, tt.fields, string(after))
			if tt.want == nil {
				assert.Nil(t, got.Reasoning)
				assert.Empty(t, got.ReasoningOptions)
				return
			}
			require.NotNil(t, got.Reasoning)
			assert.Equal(t, tt.want, got.Reasoning.SupportedEfforts)
			require.Len(t, got.ReasoningOptions, 1)
			assert.Equal(t, tt.want, got.ReasoningOptions[0].Values)
			assert.Equal(t, []string{"reasoning", "reasoning_effort"}, got.SupportedParameters)
		})
	}
}

func TestServer_PeerCatalogReasoningNormalization(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  legacy_object:
    proxy: http://legacy-object.invalid
    models: [add .*]
  legacy_bool:
    proxy: http://legacy-bool.invalid
    models: [add .*]
  preserve:
    proxy: http://preserve.invalid
    models: [add .*]
`))
	require.NoError(t, err)
	cfg.SetDiscoveredPeerModels("legacy_object", []config.DiscoveredPeerModel{{
		ID: "legacy-object-model",
		Record: map[string]any{
			"id": "legacy-object-model",
			"capabilities": map[string]any{
				"reasoning": map[string]any{
					"supported": true,
					"efforts":   []any{"low", "high"},
				},
			},
		},
	}})
	cfg.SetDiscoveredPeerModels("legacy_bool", []config.DiscoveredPeerModel{{
		ID: "legacy-bool-model",
		Record: map[string]any{
			"id": "legacy-bool-model",
			"capabilities": map[string]any{
				"reasoning":         true,
				"reasoning_efforts": []any{"none", "low"},
			},
		},
	}})
	cfg.SetDiscoveredPeerModels("preserve", []config.DiscoveredPeerModel{{
		ID: "preserve-model",
		Record: map[string]any{
			"id": "preserve-model",
			"reasoning": map[string]any{
				"mandatory":         true,
				"supported_efforts": []any{"low", "high"},
			},
			"capabilities": map[string]any{
				"effort": map[string]any{
					"supported": false,
					"low":       map[string]any{"supported": false},
					"high":      map[string]any{"supported": true},
				},
				"thinking": map[string]any{
					"supported": true,
					"types": map[string]any{
						"adaptive": map[string]any{"supported": true},
					},
				},
			},
		},
	}})

	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[string]modelRecord)
	for _, rec := range resp.Data {
		byID[rec.ID] = rec
	}

	legacyObject := byID["legacy_object/legacy-object-model"]
	require.NotNil(t, legacyObject.Reasoning)
	assert.Equal(t, []string{"low", "high"}, legacyObject.Reasoning.SupportedEfforts)
	assert.NotContains(t, legacyObject.Capabilities, "reasoning")
	assert.NotNil(t, legacyObject.Capabilities["effort"])
	assert.NotNil(t, legacyObject.Capabilities["thinking"])

	legacyBool := byID["legacy_bool/legacy-bool-model"]
	require.NotNil(t, legacyBool.Reasoning)
	assert.Equal(t, []string{"none", "low"}, legacyBool.Reasoning.SupportedEfforts)
	assert.NotContains(t, legacyBool.Capabilities, "reasoning")
	assert.NotContains(t, legacyBool.Capabilities, "reasoning_efforts")
	assert.Contains(t, legacyBool.Tags, "reasoning")

	preserved := byID["preserve/preserve-model"]
	require.NotNil(t, preserved.Reasoning)
	assert.True(t, preserved.Reasoning.Mandatory)
	effort, ok := preserved.Capabilities["effort"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, effort["supported"])
	low, ok := effort["low"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, low["supported"])
	high, ok := effort["high"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, high["supported"])
	thinking, ok := preserved.Capabilities["thinking"].(map[string]any)
	require.True(t, ok)
	types, ok := thinking["types"].(map[string]any)
	require.True(t, ok)
	adaptive, ok := types["adaptive"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, adaptive["supported"])
	disabled, ok := types["disabled"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, disabled["supported"])
}

func TestServer_LiteralPeerReasoningFromCatalogRecord(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  or:
    proxy: http://openrouter.invalid
    models:
      - deepseek/deepseek-v4.1-flash-1214
`))
	require.NoError(t, err)
	cfg.SetDiscoveredPeerModels("or", []config.DiscoveredPeerModel{{
		ID: "deepseek/deepseek-v4.1-flash-1214",
		Record: map[string]any{
			"id":   "deepseek/deepseek-v4.1-flash-1214",
			"name": "DeepSeek V4.1 Flash",
			"reasoning": map[string]any{
				"mandatory":         false,
				"default_enabled":   true,
				"supported_efforts": []any{"max", "high", "low", "none"},
			},
			"supported_parameters": []any{"reasoning", "reasoning_effort", "tools"},
		},
	}})

	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byID := make(map[string]modelRecord)
	for _, rec := range resp.Data {
		byID[rec.ID] = rec
	}
	rec, ok := byID["or/deepseek/deepseek-v4.1-flash-1214"]
	require.True(t, ok)
	require.NotNil(t, rec.Reasoning)
	assert.False(t, rec.Reasoning.Mandatory)
	assert.Equal(t, []string{"max", "high", "low", "none"}, rec.Reasoning.SupportedEfforts)
	effort, ok := rec.Capabilities["effort"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, effort["supported"])
	assert.Contains(t, rec.Tags, "reasoning")
	ls, ok := rec.Meta["llamaswap"].(map[string]any)
	require.True(t, ok)
	rm, ok := ls["reasoning"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, rm["supported"])
	require.Len(t, rec.ReasoningOptions, 1)
	assert.Equal(t, "effort", rec.ReasoningOptions[0].Type)
	assert.Equal(t, []string{"max", "high", "low", "none"}, rec.ReasoningOptions[0].Values)
}

func TestServer_PeerCatalogInvalidWindow(t *testing.T) {
	for _, tt := range []struct {
		name           string
		length, window any
		wantWindow     int
	}{
		{"string", 4096, "auto", 4096},
		{"fraction", 4096, 1.5, 4096},
		{"overflow", 4096, 1e30, 4096},
		{"object", 4096, map[string]any{}, 4096},
		{"array", 4096, []any{}, 4096},
		{"invalid length", false, 7214, 7214},
		{"both invalid", "4096", "auto", 0},
		{"null", 4096, nil, 4096},
		{"distinct", 4096, 7214, 7214},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := map[string]any{
				"id": "m", "name": "Model", "description": "description",
				"context_length": tt.length, "context_window": tt.window,
				"capabilities": map[string]any{"vision": true},
			}
			before, err := json.Marshal(record)
			require.NoError(t, err)
			got, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			assert.Equal(t, "p: Model", got.Name)
			assert.Equal(t, "description", got.Description)
			assert.Equal(t, true, got.Capabilities["vision"])
			assert.Equal(t, tt.wantWindow, got.ContextWindow)
			if tt.length == 4096 {
				assert.Equal(t, 4096, got.ContextLength)
			}
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}

	_, ok := peerCatalogRecord("p/m", "p", "m", map[string]any{"name": false, "context_window": "auto"}, 1)
	assert.False(t, ok, "unrelated decode errors still reject the entry")
}

func TestServer_PeerCatalogThinking(t *testing.T) {
	for _, tc := range []struct {
		name, record string
		supported    bool
	}{
		{"flag", `{"capabilities":{"thinking":true,"custom":"keep"}}`, true},
		{"parameter", `{"supported_parameters":["temperature","thinking"]}`, true},
		{"uppercase", `{"supported_parameters":["THINKING"]}`, true},
		{"object", `{"capabilities":{"thinking":{"supported":true}}}`, true},
		{"disabled", `{"capabilities":{"thinking":false}}`, false},
		{"wrong type", `{"capabilities":{"thinking":"true"}}`, false},
		{"unrelated", `{"supported_parameters":["thinking_budget"]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.record), &record))
			rec, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.JSONEq(t, tc.record, string(after))
			if !tc.supported {
				assert.Nil(t, rec.Reasoning)
				assert.NotContains(t, rec.SupportedParameters, "reasoning")
				return
			}
			require.NotNil(t, rec.Reasoning)
			assert.Empty(t, rec.Reasoning.SupportedEfforts)
			assert.Contains(t, rec.Tags, "reasoning")
			assert.Contains(t, rec.SupportedParameters, "reasoning_effort")
			if params, ok := record["supported_parameters"].([]any); ok {
				for _, param := range params {
					assert.Contains(t, rec.SupportedParameters, param)
				}
			}
			if tc.name == "flag" {
				assert.Equal(t, true, rec.Capabilities["thinking"])
				assert.Equal(t, "keep", rec.Capabilities["custom"])
			}
		})
	}
}

func TestServer_PeerCatalogNameArrays(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		params, tags []string
	}{
		{"parameters", `"supported_parameters":["temperature",{"name":"tools"},"reasoning"]`, []string{"temperature", "reasoning", "reasoning_effort"}, []string{"reasoning"}},
		{"tags", `"tags":["custom",{"feature":"vision"},"reasoning"]`, []string{"reasoning", "reasoning_effort"}, []string{"custom", "reasoning"}},
		{"both", `"supported_parameters":["tools",123,"tool_choice"],"tags":[true,"custom"]`, []string{"tools", "tool_choice"}, []string{"custom"}},
		{"null", `"supported_parameters":["temperature",null,"tools"],"tags":[null,"custom"]`, []string{"temperature", "tools"}, []string{"custom"}},
		{"nested", `"supported_parameters":[["reasoning"],{"thinking":true}],"tags":[["reasoning"],false]`, []string{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"context_length":4096,"description":"keep",` + tc.fields + `}`
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &record))
			got, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			assert.Equal(t, 4096, got.ContextLength)
			assert.Equal(t, "keep", got.Description)
			assert.Equal(t, tc.params, got.SupportedParameters)
			assert.Equal(t, tc.tags, got.Tags)
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.JSONEq(t, raw, string(after))
		})
	}
	_, ok := peerCatalogRecord("p/m", "p", "m", map[string]any{"tags": "reasoning"}, 1)
	assert.False(t, ok)
}

func TestServer_PeerCatalogEffortValues(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		mandatory    bool
		levels       []string
	}{
		{"reasoning", `"reasoning":{"mandatory":true,"supported_efforts":["low",false,{"id":"max"},"high"]}`, true, []string{"low", "high"}},
		{"option", `"reasoning_options":[{"type":"effort","values":["low",5,["max"],"high"]}]`, false, []string{"low", "high"}},
		{"null", `"reasoning_options":[{"type":"effort","values":["low",null,"high"]}]`, false, []string{"low", "high"}},
		{"nested", `"reasoning":{"supported_efforts":[["low"],{"id":"high"}]}`, false, nil},
		{"fallback", `"reasoning":{"supported_efforts":[false]},"reasoning_options":[{"type":"effort","values":["medium"]}]`, false, []string{"medium"}},
		{"multiple", `"reasoning_options":[{"type":"mode","values":["fast","slow"]},{"type":"effort","values":[false,"high"]}]`, false, []string{"high"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"context_length":4096,"description":"keep",` + tc.fields + `}`
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &record))
			rec, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			assert.Equal(t, 4096, rec.ContextLength)
			assert.Equal(t, "keep", rec.Description)
			require.NotNil(t, rec.Reasoning)
			assert.Equal(t, tc.mandatory, rec.Reasoning.Mandatory)
			assert.ElementsMatch(t, tc.levels, rec.Reasoning.SupportedEfforts)
			if tc.name == "multiple" {
				require.Len(t, rec.ReasoningOptions, 2)
				assert.Equal(t, []string{"fast", "slow"}, rec.ReasoningOptions[0].Values)
			}
			if len(tc.levels) > 0 {
				require.NotEmpty(t, rec.ReasoningOptions)
				last := rec.ReasoningOptions[len(rec.ReasoningOptions)-1]
				assert.Equal(t, "effort", last.Type)
				assert.Equal(t, tc.levels, last.Values)
			}
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.JSONEq(t, raw, string(after))
		})
	}
	for _, raw := range []string{`{"reasoning":{"supported_efforts":"high"}}`, `{"reasoning_options":[{"type":"effort","values":true}]}`, `{"reasoning":{"mandatory":"yes"}}`} {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &record))
		_, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
		assert.False(t, ok)
	}
}

func TestServer_APIRefreshPeer(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  kitchen:
    proxy: http://kitchen.invalid
    models:
      - static
`))
	require.NoError(t, err)
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/peers/kitchen/refresh", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"id":"kitchen","models":1}`, w.Body.String())

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/peers/nope/refresh", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestServer_PeerCatalogLlamaModalities(t *testing.T) {
	for _, tt := range []struct {
		name, owner string
		in, out     []any
		flags, want map[string]any
	}{
		{"decision", "llamacpp", []any{"text", "image", "video"}, []any{"decisions"}, nil,
			map[string]any{"vision": true, "decisions": true}},
		{"speech and transcription", "llamacpp", []any{"text", "audio"}, []any{"text", "audio"}, nil,
			map[string]any{"audio_speech": true, "audio_transcriptions": true}},
		{"speech", " LlamaCpp ", []any{"text"}, []any{"audio"}, nil, map[string]any{"audio_speech": true}},
		{"explicit flags", "llamacpp", []any{"image"}, []any{"decisions"},
			map[string]any{"vision": false, "custom": true}, map[string]any{"vision": false, "custom": true, "decisions": true}},
		{"other provider", "other", []any{"image"}, []any{"decisions"}, nil, nil},
		{"text", "llamacpp", []any{"text"}, []any{"text"}, nil, nil},
		{"non-string", "llamacpp", []any{float64(1), false}, []any{nil}, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			arch := map[string]any{"input_modalities": tt.in, "output_modalities": tt.out, "custom": "keep"}
			record := map[string]any{"id": "m", "owned_by": tt.owner, "architecture": arch, "capabilities": tt.flags}
			before, err := json.Marshal(record)
			require.NoError(t, err)
			got, ok := peerCatalogRecord("p/m", "p", "m", record, 1)
			require.True(t, ok)
			assert.Equal(t, tt.want, got.Capabilities)
			assert.Equal(t, arch, got.Architecture)
			assert.Empty(t, got.SupportedParameters)
			after, err := json.Marshal(record)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}
