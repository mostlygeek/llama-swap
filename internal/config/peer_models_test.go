package config

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPeerConfig_CatalogDefaults(t *testing.T) {
	t.Run("literal models fetch metadata without enabling discovery", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\nmodels: [a, b]\n"), &peer))
		assert.False(t, peer.Discovery())
		assert.Equal(t, &PeerCatalogConfig{Path: "/v1/models", Refresh: 120, Limit: 512}, peer.Catalog)
		assert.Equal(t, []string{"a", "b"}, peer.LiteralModels())
	})

	t.Run("omitted models discover everything", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\n"), &peer))
		require.True(t, peer.Discovery())
		assert.Equal(t, &PeerCatalogConfig{Path: "/v1/models", Refresh: 120, Limit: 512}, peer.Catalog)
		selected, _ := peer.SelectCatalogModels([]string{"x", "y"})
		assert.Equal(t, []string{"x", "y"}, selected)
	})

	t.Run("add rule enables discovery", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\nmodels:\n  - a\n  - add qwen\n"), &peer))
		assert.True(t, peer.Discovery())
		assert.Equal(t, []string{"a"}, peer.LiteralModels())
	})

	t.Run("catalog settings are kept", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte(`
proxy: http://h
catalog:
  path: /api/models
  refresh: 30
  limit: 2
  transitive: true
models:
  - a
`), &peer))
		assert.Equal(t, &PeerCatalogConfig{Path: "/api/models", Refresh: 30, Limit: 2, Transitive: true}, peer.Catalog)
	})

	t.Run("keyword must be followed by whitespace", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\nmodels:\n  - address-model\n  - removed-me\n  - \"add\\tqwen\"\n"), &peer))
		assert.Equal(t, []string{"address-model", "removed-me"}, peer.LiteralModels())
		assert.True(t, peer.Discovery())
		selected, _ := peer.SelectCatalogModels([]string{"qwen-8b", "llama"})
		assert.Equal(t, []string{"qwen-8b"}, selected)
	})

	t.Run("regex may contain colons and spaces", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\nmodels:\n  - add  qwen:(8b|32b) q4\n"), &peer))
		selected, _ := peer.SelectCatalogModels([]string{"qwen:8b q4", "qwen:14b q4"})
		assert.Equal(t, []string{"qwen:8b q4"}, selected)
	})
}

func TestPeerConfig_CatalogDisabled(t *testing.T) {
	t.Run("static models still route, rules and discovery do not", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte(`
proxy: http://h
catalog:
  disabled: true
models:
  - static
  - add qwen
`), &peer))
		assert.True(t, peer.CatalogDisabled())
		assert.False(t, peer.Discovery())
		assert.Equal(t, []string{"static"}, peer.LiteralModels())
		selected, truncated := peer.SelectCatalogModels([]string{"qwen-8b", "static"})
		assert.Empty(t, selected)
		assert.Zero(t, truncated)
	})

	t.Run("omitted models stay empty instead of discovering everything", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\ncatalog:\n  disabled: true\n"), &peer))
		assert.Empty(t, peer.Models)
		assert.False(t, peer.Discovery())
	})

	t.Run("explicitly enabled catalog still discovers", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\ncatalog:\n  disabled: false\n"), &peer))
		assert.False(t, peer.CatalogDisabled())
		assert.True(t, peer.Discovery())
	})
}

func TestPeerConfig_SelectCatalogModels(t *testing.T) {
	load := func(t *testing.T, rules string) PeerConfig {
		t.Helper()
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\nmodels:\n"+rules), &peer))
		return peer
	}
	catalog := []string{"qwen-8b", "qwen-32b", "qwen-embed", "llama-8b", "literal"}

	tests := []struct {
		name  string
		rules string
		want  []string
	}{
		{
			name:  "add matches anywhere in the id",
			rules: "  - add 8b\n",
			want:  []string{"llama-8b", "qwen-8b"},
		},
		{
			name:  "remove drops earlier adds",
			rules: "  - add qwen\n  - remove embed\n",
			want:  []string{"qwen-32b", "qwen-8b"},
		},
		{
			name:  "later add brings models back",
			rules: "  - add qwen\n  - remove qwen-8b\n  - add 8b\n",
			want:  []string{"llama-8b", "qwen-32b", "qwen-8b", "qwen-embed"},
		},
		{
			name:  "remove does not affect later adds",
			rules: "  - add qwen\n  - remove llama\n  - add llama\n",
			want:  []string{"llama-8b", "qwen-32b", "qwen-8b", "qwen-embed"},
		},
		{
			name:  "literals are not returned and not removed",
			rules: "  - literal\n  - add .*\n  - remove literal|qwen\n",
			want:  []string{"llama-8b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer := load(t, tt.rules)
			got, truncated := peer.SelectCatalogModels(catalog)
			assert.Equal(t, tt.want, got)
			assert.Zero(t, truncated)
			if strings.Contains(tt.rules, "- literal") {
				assert.Equal(t, []string{"literal"}, peer.LiteralModels())
			}
		})
	}

	t.Run("limit keeps the first ids in sorted order", func(t *testing.T) {
		var peer PeerConfig
		require.NoError(t, yaml.Unmarshal([]byte("proxy: http://h\ncatalog:\n  limit: 2\n"), &peer))
		got, truncated := peer.SelectCatalogModels(catalog)
		assert.Equal(t, []string{"literal", "llama-8b"}, got)
		assert.Equal(t, 3, truncated)
	})
}

func TestConfig_SetDiscoveredPeerModels(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  local:
    cmd: llama-server --port ${PORT}
    aliases: [kitchen/alias-clash]
peers:
  kitchen:
    proxy: http://kitchen
    models:
      - static
      - add .*
  garage:
    proxy: http://garage
    models: [shared]
`))
	require.NoError(t, err)

	// Copies share the index, as the router and server each hold one.
	copied := cfg

	assert.Equal(t, []string{"static"}, cfg.PeerModelIDs("kitchen"))

	dropped, changed := cfg.SetDiscoveredPeerModels("kitchen", []DiscoveredPeerModel{
		{ID: "static", Record: map[string]any{"id": "static", "context_length": float64(4096)}},
		{ID: "fresh", Record: map[string]any{"id": "fresh", "name": "Fresh"}},
		{ID: "shared"},
		{ID: "alias-clash"},
	})
	assert.True(t, changed)
	assert.Equal(t, []string{"kitchen/alias-clash"}, dropped["kitchen"])

	assert.Equal(t, []string{"static", "fresh", "shared"}, copied.PeerModelIDs("kitchen"))

	peerID, modelID, found := copied.ResolvePeerModel("fresh")
	assert.True(t, found)
	assert.Equal(t, "kitchen", peerID)
	assert.Equal(t, "fresh", modelID)

	// Two peers provide "shared", so only the qualified names route.
	_, _, found = copied.ResolvePeerModel("shared")
	assert.False(t, found)
	_, _, found = copied.ResolvePeerModel("kitchen/shared")
	assert.True(t, found)

	record, ok := copied.PeerModelRecord("kitchen", "static")
	assert.True(t, ok)
	assert.Equal(t, float64(4096), record["context_length"])

	_, changed = cfg.SetDiscoveredPeerModels("kitchen", []DiscoveredPeerModel{
		{ID: "static", Record: map[string]any{"id": "static", "context_length": float64(4096)}},
		{ID: "fresh", Record: map[string]any{"id": "fresh", "name": "Fresh"}},
		{ID: "shared"},
		{ID: "alias-clash"},
	})
	assert.False(t, changed, "same catalog again")

	_, changed = cfg.SetDiscoveredPeerModels("kitchen", nil)
	assert.True(t, changed)
	assert.Equal(t, []string{"static"}, copied.PeerModelIDs("kitchen"))
	_, _, found = copied.ResolvePeerModel("fresh")
	assert.False(t, found)
}

func TestConfig_DiscoveryPeerTargets(t *testing.T) {
	base := `
models:
  local:
    cmd: llama-server --port ${PORT}
peers:
  kitchen:
    proxy: http://kitchen
  garage:
    proxy: http://garage
    models: [known]
`
	t.Run("selector and pin may name a discovery peer model", func(t *testing.T) {
		_, err := LoadConfigFromReader(strings.NewReader(base + `
selectors:
  spill:
    strategy: spillover
    targets: [local, kitchen/later]
profiles:
  p:
    pins:
      fast: kitchen/later
`))
		require.NoError(t, err)
	})

	t.Run("unknown model on a static peer is still an error", func(t *testing.T) {
		_, err := LoadConfigFromReader(strings.NewReader(base + `
profiles:
  p:
    pins:
      fast: garage/unknown
`))
		require.Error(t, err)
	})

	t.Run("DiscoveryPeerFor", func(t *testing.T) {
		cfg, err := LoadConfigFromReader(strings.NewReader(base))
		require.NoError(t, err)
		peerID, modelID, ok := cfg.DiscoveryPeerFor("kitchen/org/model")
		assert.True(t, ok)
		assert.Equal(t, "kitchen", peerID)
		assert.Equal(t, "org/model", modelID)
		_, _, ok = cfg.DiscoveryPeerFor("garage/known")
		assert.False(t, ok)
		_, _, ok = cfg.DiscoveryPeerFor("kitchen/")
		assert.False(t, ok)
	})
}

func TestConfig_UnchangedPeerCatalog(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
models:
  local:
    cmd: echo ${PORT}
    aliases: [west/hidden]
peers:
  west:
    proxy: http://west.invalid
  east:
    proxy: http://east.invalid
`))
	require.NoError(t, err)
	catalog := func(tools bool) []DiscoveredPeerModel {
		return []DiscoveredPeerModel{
			{ID: "hidden"},
			{ID: "chat", Record: map[string]any{"meta": map[string]any{"tools": tools}}},
		}
	}
	dropped, changed := cfg.SetDiscoveredPeerModels("west", catalog(false))
	require.True(t, changed)
	require.NotEmpty(t, dropped)
	cfg.SetDiscoveredPeerModels("east", []DiscoveredPeerModel{{ID: "other"}})
	before := cfg.peerModels.cur.Load()

	// A new response with identical content keeps the current index, including
	// the other peer's models and the collision reported for this peer.
	again, changed := cfg.SetDiscoveredPeerModels("west", catalog(false))
	assert.False(t, changed)
	assert.Equal(t, dropped, again)
	assert.Same(t, before, cfg.peerModels.cur.Load())
	assert.Equal(t, []string{"other"}, cfg.PeerModelIDs("east"))

	// A metadata-only change still replaces the published record.
	_, changed = cfg.SetDiscoveredPeerModels("west", catalog(true))
	require.True(t, changed)
	record, ok := cfg.PeerModelRecord("west", "chat")
	require.True(t, ok)
	assert.Equal(t, map[string]any{"tools": true}, record["meta"])

	cfg.SetDiscoveredPeerModels("west", []DiscoveredPeerModel{{ID: "chat"}})
	_, changed = cfg.SetDiscoveredPeerModels("west", []DiscoveredPeerModel{{ID: "chat", Record: map[string]any{}}})
	require.True(t, changed)
	_, ok = cfg.PeerModelRecord("west", "chat")
	assert.True(t, ok, "an empty record is still present")
}

func TestConfig_SetDiscoveredPeerModelsKeepsOtherPeers(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
peers:
  kitchen:
    proxy: http://kitchen
    models:
      - static
      - add .*
  garage:
    proxy: http://garage
`))
	require.NoError(t, err)

	cfg.SetDiscoveredPeerModels("kitchen", []DiscoveredPeerModel{
		{ID: "static", Record: map[string]any{"id": "static", "name": "Static"}},
		{ID: "fresh", Record: map[string]any{"id": "fresh", "name": "Fresh"}},
	})
	cfg.SetDiscoveredPeerModels("garage", []DiscoveredPeerModel{{ID: "other"}})

	// garage's refresh keeps kitchen's literal model record and its
	// discovered model.
	record, ok := cfg.PeerModelRecord("kitchen", "static")
	require.True(t, ok, "literal model record kept")
	assert.Equal(t, "Static", record["name"])
	record, ok = cfg.PeerModelRecord("kitchen", "fresh")
	require.True(t, ok)
	assert.Equal(t, "Fresh", record["name"])
	assert.Equal(t, []string{"static", "fresh"}, cfg.PeerModelIDs("kitchen"))
}

func TestPeerIndex_ReservedCatalogNames(t *testing.T) {
	cfg := Config{
		Models:    map[string]ModelConfig{"p/local": {Aliases: []string{"p/alias"}}},
		aliases:   map[string]string{"p/extra": "p/local"},
		Selectors: map[string]SelectorConfig{"p/select": {}},
		Profiles:  map[string]ProfileConfig{"work": {Pins: map[string]string{"p/pin": "p/local"}}},
		Peers:     map[string]PeerConfig{"p": {Models: []string{"add .*"}}},
	}
	cfg.peerModels = newPeerModels(cfg)
	list := []DiscoveredPeerModel{{ID: "local"}, {ID: "alias"}, {ID: "extra"}, {ID: "select"}, {ID: "pin"}, {ID: "available"}}
	for i := 0; i < 2; i++ {
		dropped, changed := cfg.SetDiscoveredPeerModels("p", list)
		assert.Equal(t, i == 0, changed)
		assert.Equal(t, []string{"p/local", "p/alias", "p/extra", "p/select", "p/pin"}, dropped["p"])
		assert.Equal(t, []string{"available"}, cfg.PeerModelIDs("p"))
	}
}

func BenchmarkPeerIndexCatalog(b *testing.B) {
	cfg := Config{Models: make(map[string]ModelConfig), Peers: map[string]PeerConfig{"p": {Models: []string{"add .*"}}}}
	var list []DiscoveredPeerModel
	for i := range 512 {
		id := strconv.Itoa(i)
		cfg.Models["local"+id] = ModelConfig{Aliases: []string{"alias" + id}}
		list = append(list, DiscoveredPeerModel{ID: "remote" + id})
	}
	catalogs := map[string][]DiscoveredPeerModel{"p": list}
	for b.Loop() {
		buildPeerIndex(&cfg, catalogs)
	}
}
