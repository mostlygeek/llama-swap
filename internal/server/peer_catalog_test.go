package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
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

// The replacement can start discovery before the old server gets to
// Shutdown. A delayed response must not outlive that handoff.
func TestServer_PeerCatalogHandoff(t *testing.T) {
	first, canceled, next := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			close(first)
			<-r.Context().Done()
			close(canceled)
		case 2:
			io.WriteString(w, `{"data":[{"id":"new"}]}`)
			close(next)
		}
	}))
	defer upstream.Close()
	cfg := func() config.Config {
		c, err := config.LoadConfigFromReader(strings.NewReader(`
peers:
  kitchen:
    proxy: ` + upstream.URL + `
    models: [chat]
    catalog: {refresh: 3600}
`))
		require.NoError(t, err)
		return c
	}
	logs := logmon.NewGroup(io.Discard, true, true, true)
	st, err := sqlite.New("", "")
	require.NoError(t, err)
	defer st.Close()
	old, err := New(cfg(), logs, nil, st, BuildInfo{}, nil, nil, nil)
	require.NoError(t, err)
	defer old.Shutdown(0)
	wait := func(done chan struct{}, what string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}
	wait(first, "initial discovery")
	_, err = NewReplacement(old, cfg(), logs, nil, nil, BuildInfo{}, nil, nil, nil)
	require.Error(t, err)
	select {
	case <-canceled:
		t.Fatal("failed reload stopped discovery")
	default:
	}
	replacement, err := NewReplacement(old, cfg(), logs, nil, st, BuildInfo{}, nil, nil, nil)
	require.NoError(t, err)
	defer replacement.Shutdown(0)
	wait(next, "replacement discovery")
	wait(canceled, "old discovery to stop before shutdown")
}
