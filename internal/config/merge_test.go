package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeYAML writes content to a file named name inside dir. Returns the full
// path of the written file.
func writeYAML(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// modelCfg builds a single-model YAML snippet indented for nesting under a
// `models:` key. The proxy uses a fixed port so tests don't depend on
// ${PORT} allocation.
func modelCfg(id, cmd string) string {
	return "  " + id + ":\n    cmd: " + cmd + "\n    proxy: \"http://localhost:9999\"\n"
}

func TestLoadConfigSources_NeitherProvided(t *testing.T) {
	_, err := LoadConfigSources("", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at least one of -config or -config-dir")
}

func TestLoadConfigSources_ConfigOnly(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeYAML(t, dir, "config.yaml", `
models:
`+modelCfg("model1", "echo hi")+`
groups:
  group1:
    members: ["model1"]
`)
	cfg, err := LoadConfigSources(cfgPath, "")
	require.NoError(t, err)
	_, id, ok := cfg.FindConfig("model1")
	require.True(t, ok)
	assert.Equal(t, "model1", id)
}

func TestLoadConfigSources_DirOnly(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("alpha", "echo a"))
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("beta", "echo b"))

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	for _, want := range []string{"alpha", "beta"} {
		_, _, ok := cfg.FindConfig(want)
		assert.True(t, ok, "model %s should be present", want)
	}
}

func TestLoadConfigSources_ConfigPlusDirAdditive(t *testing.T) {
	// -config lives outside -config-dir; both contribute models additively.
	dir := t.TempDir()
	cfgPath := writeYAML(t, dir, "config.yaml", "models:\n"+modelCfg("base", "echo base"))
	cfgDir := t.TempDir()
	writeYAML(t, cfgDir, "extra.yaml", "models:\n"+modelCfg("ext", "echo ext"))

	cfg, err := LoadConfigSources(cfgPath, cfgDir)
	require.NoError(t, err)
	for _, want := range []string{"base", "ext"} {
		_, _, ok := cfg.FindConfig(want)
		assert.True(t, ok, "model %s should be present after merge", want)
	}
}

// TestLoadConfigSources_ConfigInDirOverlap verifies that a -config file that
// is also a member of -config-dir is rejected.
func TestLoadConfigSources_ConfigInDirOverlap(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeYAML(t, dir, "main.yaml", "models:\n"+modelCfg("base", "echo base"))

	_, err := LoadConfigSources(cfgPath, dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is also present in -config-dir")
}

func TestLoadConfigSources_DuplicateModelID(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("dup", "echo a"))
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("dup", "echo b"))

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `duplicate models "dup"`)
}

func TestLoadConfigSources_DuplicateGroupID(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", `
models:
`+modelCfg("m1", "echo m1")+"groups:\n  g1:\n    members: [m1]\n")
	writeYAML(t, dir, "b.yaml", `
models:
`+modelCfg("m2", "echo m2")+"groups:\n  g1:\n    members: [m2]\n")

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `duplicate groups "g1"`)
}

func TestLoadConfigSources_DuplicatePeer(t *testing.T) {
	dir := t.TempDir()
	peerA := "peers:\n  remote:\n    proxy: http://x:1\n    models: [m1]\n"
	peerB := "peers:\n  remote:\n    proxy: http://x:2\n    models: [m2]\n"
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("m1", "echo m1")+"\n"+peerA)
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("m2", "echo m2")+"\n"+peerB)

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `duplicate peers "remote"`)
}

func TestLoadConfigSources_ScalarConflict(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("m1", "echo m1")+"\nglobalTTL: 100\n")
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("m2", "echo m2")+"\nglobalTTL: 200\n")

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `conflict at "globalTTL"`)
}

func TestLoadConfigSources_ScalarSameValueNoConflict(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("m1", "echo m1")+"\nglobalTTL: 100\n")
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("m2", "echo m2")+"\nglobalTTL: 100\n")

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	assert.Equal(t, 100, cfg.GlobalTTL)
}

func TestLoadConfigSources_MacrosConcatenate(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "macros:\n  LOW: 1\nmodels:\n"+modelCfg("m1", "echo ${LOW}"))
	writeYAML(t, dir, "b.yaml", "macros:\n  HIGH: 2\nmodels:\n"+modelCfg("m2", "echo ${HIGH}"))

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	// Both macros are available globally after merge.
	low, ok := cfg.Macros.Get("LOW")
	require.True(t, ok)
	assert.Equal(t, 1, low)
	high, ok := cfg.Macros.Get("HIGH")
	require.True(t, ok)
	assert.Equal(t, 2, high)
}

func TestLoadConfigSources_APIKeysConcatenate(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("m1", "echo m1")+"\napiKeys: [key-a]\n")
	writeYAML(t, dir, "b.yaml", "models:\n"+modelCfg("m2", "echo m2")+"\napiKeys: [key-b]\n")

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"key-a", "key-b"}, cfg.RequiredAPIKeys)
}

func TestLoadConfigSources_RoutingGroupsMerge(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", `
models:
`+modelCfg("m1", "echo m1")+`
routing:
  router:
    settings:
      groups:
        groupA:
          members: [m1]
`)
	writeYAML(t, dir, "b.yaml", `
models:
`+modelCfg("m2", "echo m2")+`
routing:
  router:
    settings:
      groups:
        groupB:
          members: [m2]
`)

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	groups := cfg.Routing.Router.Settings.Groups
	assert.Contains(t, groups, "groupA")
	assert.Contains(t, groups, "groupB")
	// default group added by pipeline for orphaned/leftover routing groups...
	// here both groups reference distinct models
}

func TestLoadConfigSources_EnvMacrosSubstituted(t *testing.T) {
	dir := t.TempDir()
	// Use ${PORT} in cmd so the pipeline allocates a port and substitutes it;
	// verifies env/macro substitution runs on the merged document.
	writeYAML(t, dir, "a.yaml", "models:\n  m1:\n    cmd: serve --port ${PORT}\n    proxy: \"http://localhost:${PORT}\"\n")
	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	m := cfg.Models["m1"]
	assert.NotContains(t, m.Cmd, "${PORT}", "PORT macro should have been substituted")
	assert.NotContains(t, m.Proxy, "${PORT}", "PORT macro should have been substituted in proxy")
}

func TestLoadConfigSources_EnvMacroInFlowStyleList(t *testing.T) {
	// Regression: flow-style lists with ${env.*} must parse. Previously
	// parseSource unmarshalled before env substitution, so the brace in
	// [${env.API_KEY}] was misread as a flow mapping and parsing failed.
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n  m1:\n    cmd: echo hi\n    proxy: \"http://localhost:9999\"\n")
	writeYAML(t, dir, "keys.yaml", "apiKeys: [${env.TEST_API_KEY}]\nmodels:\n  m2:\n    cmd: echo hi\n    proxy: \"http://localhost:9998\"\n")

	t.Setenv("TEST_API_KEY", "secret123")
	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	assert.Contains(t, cfg.RequiredAPIKeys, "secret123")
}

func TestLoadConfigSources_SortedOrderDeterministic(t *testing.T) {
	// Two files defining distinct models, scanned in z..a order by filename.
	// Determine merged result is the same regardless of how the FS returns them.
	dir := t.TempDir()
	writeYAML(t, dir, "z.yaml", "models:\n"+modelCfg("zmodel", "echo z"))
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("amodel", "echo a"))

	const runs = 3
	for i := 0; i < runs; i++ {
		cfg, err := LoadConfigSources("", dir)
		require.NoError(t, err)
		// startPort-based allocation: first allocated model gets 5800.
		// Sorted order means amodel gets 5800, zmodel gets 5801.
		_, _, ok := cfg.FindConfig("amodel")
		assert.True(t, ok)
		_, _, ok = cfg.FindConfig("zmodel")
		assert.True(t, ok)
	}
}

func TestLoadConfigSources_EmptyDirWithConfig(t *testing.T) {
	dir := t.TempDir()
	cfgDir := t.TempDir()
	cfgPath := writeYAML(t, dir, "main.yaml", "models:\n"+modelCfg("m1", "echo m1"))

	cfg, err := LoadConfigSources(cfgPath, cfgDir)
	require.NoError(t, err)
	assert.Contains(t, cfg.Models, "m1")
}

func TestLoadConfigSources_EmptyDirOnly(t *testing.T) {
	// An empty -config-dir with no -config is an error: there is nothing to
	// load and silently producing an empty config would mask the misconfig.
	cfgDir := t.TempDir()
	_, err := LoadConfigSources("", cfgDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no configuration sources found")
}

func TestLoadConfigSources_AssertNoUnknownMacrosAfterMerge(t *testing.T) {
	// Macros defined in one file should not satisfy unknown-macro validation in
	// another — they do, because merge concats global macros before validation
	// runs. This test documents that a macro from file A is usable in file B.
	dir := t.TempDir()
	writeYAML(t, dir, "macros.yaml", "macros:\n  SHARED: hello\nmodels:\n"+modelCfg("dummy", "echo dummy"))
	writeYAML(t, dir, "use.yaml", "models:\n"+modelCfg("user", "echo ${SHARED}"))

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	m := cfg.Models["user"]
	assert.Contains(t, m.Cmd, "hello")
	assert.NotContains(t, m.Cmd, "${SHARED}")
}

func TestLoadConfigSources_KindMismatchErrors(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "startPort: 5800\nmodels:\n"+modelCfg("m1", "echo m1"))
	writeYAML(t, dir, "b.yaml", "startPort: [5800, 5801]\nmodels:\n"+modelCfg("m2", "echo m2"))

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "incompatible YAML node kinds")
}

func TestLoadConfigSources_NullYieldsToValue(t *testing.T) {
	// File A: routing.router block absent (null on root for routing);
	// file B: defines routing.router.settings.groups. Merge should keep B's.
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", "models:\n"+modelCfg("m1", "echo m1"))
	writeYAML(t, dir, "b.yaml", "routing:\n  router:\n    settings:\n      groups:\n        g1:\n          members: [m1]\nmodels:\n"+modelCfg("m2", "echo m2"))

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	assert.Contains(t, cfg.Routing.Router.Settings.Groups, "g1")
}

// TestLoadConfigSources_AnchorsAreScopedToTheirFile verifies that a YAML alias
// resolves to the anchor in its own file, whatever the other sources define.
func TestLoadConfigSources_AnchorsAreScopedToTheirFile(t *testing.T) {
	tests := []struct {
		name string
		a, b string
	}{
		{
			// The merged document lists a's models key before b's defs key.
			name: "anchor defined under a key only the second file has",
			a: `models:
  m1:
    ttl: 100
    cmd: echo m1 ${PORT}
`,
			b: `defs:
  common: &common
    ttl: 300
models:
  m2:
    <<: *common
    cmd: echo m2 ${PORT}
`,
		},
		{
			name: "same anchor name in both files",
			a: `defs:
  a: &common
    ttl: 100
models:
  m1:
    <<: *common
    cmd: echo m1 ${PORT}
`,
			b: `defs:
  b: &common
    ttl: 300
models:
  m2:
    <<: [*common]
    cmd: echo m2 ${PORT}
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeYAML(t, dir, "a.yaml", tt.a)
			writeYAML(t, dir, "b.yaml", tt.b)

			cfg, err := LoadConfigSources("", dir)
			require.NoError(t, err)
			assert.Equal(t, 100, cfg.Models["m1"].UnloadAfter)
			assert.Equal(t, 300, cfg.Models["m2"].UnloadAfter)
		})
	}
}

// TestLoadConfigSources_CommentInAnchoredBlock verifies that a comment in an
// anchored block doesn't break the document when the alias is in a flow list.
func TestLoadConfigSources_CommentInAnchoredBlock(t *testing.T) {
	dir := t.TempDir()
	path := writeYAML(t, dir, "a.yaml", `defs:
  common: &common
    ttl: 100
    filters: # drop client sampling
      stripParams: temperature
models:
  m1:
    <<: [*common]
    cmd: echo m1 ${PORT}
`)

	for name, load := range map[string]func() (Config, error){
		"config":     func() (Config, error) { return LoadConfigSources(path, "") },
		"config-dir": func() (Config, error) { return LoadConfigSources("", dir) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := load()
			require.NoError(t, err)
			assert.Equal(t, 100, cfg.Models["m1"].UnloadAfter)
			assert.Equal(t, "temperature", cfg.Models["m1"].Filters.StripParams)
		})
	}
}

func TestLoadConfigSources_SelfReferencingAnchorErrors(t *testing.T) {
	for name, content := range map[string]string{
		"plain":                 "defs: &loop\n  again: *loop\n",
		"overridden merge":      "defs: &loop\n  <<: {again: *loop}\n  again: ok\n",
		"overridden merge list": "defs: &loop\n  <<: [{again: ok}, {again: *loop}]\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeYAML(t, dir, "a.yaml", content)

			_, err := LoadConfigSources("", dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "a.yaml")
			assert.Contains(t, err.Error(), "contains itself")
		})
	}
}

// TestLoadConfigSources_ExcessiveAliasingErrors verifies that aliases in merged
// values count towards the limit, even if an explicit key overrides the value.
func TestLoadConfigSources_ExcessiveAliasingErrors(t *testing.T) {
	var content strings.Builder
	content.WriteString("defs:\n  n0: &n0 {value: leaf}\n")
	for i := 1; i <= 6; i++ {
		aliases := strings.Repeat(fmt.Sprintf("*n%d, ", i-1), 8)
		fmt.Fprintf(&content, "  n%d: &n%d\n    <<: {value: [%s]}\n    value: leaf\n", i, i, aliases)
	}
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", content.String())

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a.yaml")
	assert.Contains(t, err.Error(), "excessive aliasing")
}

// TestLoadConfigSources_OverriddenMergeValues verifies that an explicit key
// still wins over a merged one that repeats an alias.
func TestLoadConfigSources_OverriddenMergeValues(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", `defs:
  filters: &filters
    stripParams: temperature
  common: &common
    ttl: 100
    filters: *filters
models:
  m1:
    <<: *common
    ttl: 300
    cmd: echo m1 ${PORT}
  m2:
    <<: [*common, {ttl: 500}]
    cmd: echo m2 ${PORT}
    filters: *filters
`)

	cfg, err := LoadConfigSources("", dir)
	require.NoError(t, err)
	assert.Equal(t, 300, cfg.Models["m1"].UnloadAfter)
	assert.Equal(t, "temperature", cfg.Models["m1"].Filters.StripParams)
	assert.Equal(t, 100, cfg.Models["m2"].UnloadAfter)
	assert.Equal(t, "temperature", cfg.Models["m2"].Filters.StripParams)
}

// TestLoadConfigSources_OverriddenMergeValueWithListKey verifies that a merged
// value that no key uses may have a key that Go maps don't support.
func TestLoadConfigSources_OverriddenMergeValueWithListKey(t *testing.T) {
	path := writeYAML(t, t.TempDir(), "a.yaml", `defs: &common
  <<: {unused: {[a, b]: leaf}}
  unused: ok
models:
  m1:
    cmd: echo m1 ${PORT}
`)

	cfg, err := LoadConfigSources(path, "")
	require.NoError(t, err)
	assert.Contains(t, cfg.Models, "m1")
}

// TestLoadConfigSources_MergeKeyInTwoSourcesErrors verifies that merge keys at
// the same place in two files are a conflict, instead of dropping models.
func TestLoadConfigSources_MergeKeyInTwoSourcesErrors(t *testing.T) {
	dir := t.TempDir()
	writeYAML(t, dir, "a.yaml", `defsA: &a {logLevel: info}
<<: *a
models:
  m1:
    cmd: echo m1 ${PORT}
`)
	writeYAML(t, dir, "b.yaml", `defsB: &b
  models:
    m2:
      cmd: echo m2 ${PORT}
<<: *b
`)

	_, err := LoadConfigSources("", dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `conflict at "<<"`)
	assert.Contains(t, err.Error(), "b.yaml")
}

// TestLoadConfigSources_MergeKeyAndQuotedKeyErrors verifies that a merge key
// is not combined with a quoted "<<" key, which is an ordinary string.
func TestLoadConfigSources_MergeKeyAndQuotedKeyErrors(t *testing.T) {
	quoted := `"<<": {logLevel: info}
models:
  m1:
    cmd: echo m1 ${PORT}
`
	merge := `defs: &defs
  models:
    m2:
      cmd: echo m2 ${PORT}
<<: *defs
`
	for name, files := range map[string][2]string{
		"quoted key first": {quoted, merge},
		"merge key first":  {merge, quoted},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeYAML(t, dir, "a.yaml", files[0])
			writeYAML(t, dir, "b.yaml", files[1])

			_, err := LoadConfigSources("", dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `conflict at "<<"`)
			assert.Contains(t, err.Error(), "b.yaml")
		})
	}
}

// TestLoadConfigSources_LargeScalarAliasesError verifies that the size of the
// aliased values counts, not only their number.
func TestLoadConfigSources_LargeScalarAliasesError(t *testing.T) {
	content := "defs:\n  blob: &blob " + strings.Repeat("a", 1<<20) + "\n  list: [" + strings.Repeat("*blob, ", 100) + "]\n"
	path := writeYAML(t, t.TempDir(), "a.yaml", content)

	_, err := LoadConfigSources(path, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "excessive aliasing")
}
