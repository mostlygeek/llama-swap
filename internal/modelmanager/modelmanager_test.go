package modelmanager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"

	"github.com/mostlygeek/llama-swap/internal/hw"
)

// --- GGUF fixture -----------------------------------------------------------

type kv struct {
	key string
	typ uint32
	val any
}

// buildGGUF writes a GGUF v3 header with the given metadata and tensors of
// the given byte sizes, followed by zeroed tensor data.
func buildGGUF(t *testing.T, meta []kv, tensors []struct {
	name string
	size int
}) []byte {
	t.Helper()
	var b bytes.Buffer
	le := binary.LittleEndian
	w := func(v any) { _ = binary.Write(&b, le, v) }
	str := func(s string) { w(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	w(uint32(3))
	w(uint64(len(tensors)))
	w(uint64(len(meta)))
	for _, m := range meta {
		str(m.key)
		w(m.typ)
		switch v := m.val.(type) {
		case string:
			str(v)
		case uint32:
			w(v)
		case []int32:
			w(uint32(5))
			w(uint64(len(v)))
			for _, x := range v {
				w(x)
			}
		case []string:
			w(uint32(8))
			w(uint64(len(v)))
			for _, x := range v {
				str(x)
			}
		}
	}
	var off uint64
	for _, tn := range tensors {
		str(tn.name)
		w(uint32(1))
		w(uint64(tn.size))
		w(uint32(0))
		w(off)
		off += uint64(tn.size)
	}
	for b.Len()%32 != 0 {
		b.WriteByte(0)
	}
	b.Write(make([]byte, off))
	return b.Bytes()
}

func fixtureModel(t *testing.T) []byte {
	return buildGGUF(t, []kv{
		{"general.architecture", 8, "test"},
		{"tokenizer.ggml.tokens", 9, []string{"a", "b", "c"}},
		{"test.block_count", 4, uint32(4)},
		{"test.embedding_length", 4, uint32(1024)},
		{"test.attention.head_count", 4, uint32(8)},
		// Hybrid: only layers 1 and 3 have attention.
		{"test.attention.head_count_kv", 9, []int32{0, 2, 0, 2}},
		{"test.context_length", 4, uint32(32768)},
	}, []struct {
		name string
		size int
	}{{"token_embd.weight", 4096}, {"per_layer_token_embd.weight", 8192}, {"blk.0.attn_q.weight", 1000}})
}

func TestModelManager_ParseGGUFAndEstimate(t *testing.T) {
	data := fixtureModel(t)
	h, err := parseGGUFHeader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if h.Arch != "test" || len(h.Tensors) != 3 {
		t.Fatalf("arch %q tensors %d", h.Arch, len(h.Tensors))
	}
	sizes := map[string]int64{}
	for _, tn := range h.Tensors {
		sizes[tn.Name] = tn.Size
	}
	if sizes["per_layer_token_embd.weight"] != 8192 || sizes["blk.0.attn_q.weight"] != 1000 {
		t.Fatalf("sizes from offsets: %v", sizes)
	}

	e, err := estimate([]*ggufHeader{h}, 0, 1000, "f16", 24, 10, "llama-server -ngl 99 --load-mode none")
	if err != nil {
		t.Fatal(err)
	}
	// 2 attention layers * 2 kv heads * (128+128) dims * 2 bytes.
	if e.KVBytesToken != 2*2*256*2 || e.AttnLayers != 2 {
		t.Fatalf("kv bytes/token %d layers %d", e.KVBytesToken, e.AttnLayers)
	}
	spec, err := estimate([]*ggufHeader{h}, 0, 1000, "f16", 24, 10,
		"llama-server -ngl all -np 2 --spec-type draft-mtp --spec-draft-n-max 2")
	if err != nil {
		t.Fatal(err)
	}
	if got := spec.VRAMGiB - e.VRAMGiB; got != 1 {
		t.Fatalf("draft MTP buffer overhead %.3f GiB, want 1 GiB for two slots and two draft tokens", got)
	}
	defaultSpec, err := estimate([]*ggufHeader{h}, 0, 1000, "f16", 24, 10,
		"llama-server -ngl all --spec-type draft-mtp")
	if err != nil {
		t.Fatal(err)
	}
	baseSpec, err := estimate([]*ggufHeader{h}, 0, 1000, "f16", 24, 10, "llama-server -ngl all")
	if err != nil {
		t.Fatal(err)
	}
	if got := defaultSpec.VRAMGiB - baseSpec.VRAMGiB; got != 3 {
		t.Fatalf("draft MTP default overhead %.3f GiB, want 3 GiB for three draft tokens and four default slots", got)
	}
	// Input layer (token_embd + per_layer_token_embd) on the CPU; no
	// output.weight, so a tied copy of token_embd sits on the GPU.
	if e.CPUGiB*gib != 4096+8192 || e.GPUGiB*gib != 1000+4096 || e.CPUMapped || e.Fit != "ok" {
		t.Fatalf("cpu %.0f gpu %.0f mapped %v fit %s", e.CPUGiB*gib, e.GPUGiB*gib, e.CPUMapped, e.Fit)
	}
}

func TestModelManager_PlacementFollowsLlamaCpp(t *testing.T) {
	const n = 4 // blk.0..blk.3, output layer is layer 4
	p := parsePlacement("llama-server -ngl 2 -ncmoe 1 -ot ^token_embd=CUDA0,^token_embd=CPU -nkvo")
	cases := map[string]bool{
		"blk.2.attn_q.weight":         true,  // -ngl 2 offloads layer 3 and the output layer
		"blk.3.attn_q.weight":         false, //
		"output.weight":               false, //
		"blk.3.ffn_up_exps.weight":    false, // -ncmoe 1 only covers layer 0
		"token_embd.weight":           false, // first matching -ot rule wins
		"per_layer_token_embd.weight": true,  // input layer stays on the CPU
	}
	for name, cpu := range cases {
		if got := p.cpuTensor(name, n); got != cpu {
			t.Errorf("%s: cpu=%v want %v", name, got, cpu)
		}
	}
	if !parsePlacement("llama-server -ngl 99 -ncmoe 1").cpuTensor("blk.0.ffn_up_exps.weight", n) {
		t.Error("-ncmoe 1 must keep blk.0 experts on the CPU")
	}
	if !p.kvCPU || !p.mapped || parsePlacement("x --load-mode none").mapped {
		t.Errorf("kvCPU %v mapped %v", p.kvCPU, p.mapped)
	}
}

func TestModelManager_EstimateFlagsQwen4Engram(t *testing.T) {
	// Numbers from the Qwen4-35B-A3B report: a 10.73 GiB IQ4_NL
	// per_layer_token_embd table plus ~19.1 GiB of other weights.
	h := &ggufHeader{Arch: "qwen4exp", Meta: map[string]any{"qwen4exp.block_count": uint64(40), "qwen4exp.attention.head_count": uint64(16),
		"qwen4exp.attention.head_count_kv": uint64(2), "qwen4exp.attention.key_length": uint64(256), "qwen4exp.attention.value_length": uint64(256)},
		Tensors: []ggufTensor{{Name: "per_layer_token_embd.weight", Size: 11520258048, Type: 20, Ne0: 128}, {Name: "rest", Size: 20508468838}}}
	p40 := "llama-server -ngl 99 --load-mode none --lazy-mode off"
	e, err := estimate([]*ggufHeader{h}, 0, 32768, "q8_0", 24, 10, p40)
	if err != nil {
		t.Fatal(err)
	}
	if e.Fit != "no" || math.Abs(e.CPUGiB-10.73) > 0.01 || e.RAMGiB < e.CPUGiB {
		t.Fatalf("fit %s cpu %.2f ram %.2f reasons %v", e.Fit, e.CPUGiB, e.RAMGiB, e.Reasons)
	}
	// Moving this table to VRAM does not free RAM, so no -ot hint.
	if strings.Contains(strings.Join(e.Reasons, "\n"), "-ot ") {
		t.Fatalf("misleading GPU placement hint: %v", e.Reasons)
	}
	// With the override the table goes to VRAM, but CUDA cannot gather rows
	// of 128 IQ4_NL values, so llama.cpp keeps a host copy as well: on the
	// P40 this took ~9 GB of shared memory and ran the 10 GiB container OOM.
	g, err := estimate([]*ggufHeader{h}, 0, 32768, "q8_0", 24, 10, p40+` -ot "per_layer_token_embd=CUDA0"`)
	if err != nil {
		t.Fatal(err)
	}
	if g.CPUGiB != 0 || math.Abs(g.VRAMGiB-(e.VRAMGiB+e.CPUGiB)) > 0.01 || g.RAMGiB < 10.73 || g.Fit != "no" {
		t.Fatalf("override: cpu %.2f vram %.2f ram %.2f fit %s", g.CPUGiB, g.VRAMGiB, g.RAMGiB, g.Fit)
	}
	// llama.cpp's default lazy mode reads a table this size from disk on
	// demand: neither VRAM nor RAM.
	l, err := estimate([]*ggufHeader{h}, 0, 32768, "q8_0", 24, 10, "llama-server -ngl 99 --load-mode none")
	if err != nil {
		t.Fatal(err)
	}
	if l.CPUGiB != 0 || l.RAMGiB > 2 || math.Abs(l.VRAMGiB-e.VRAMGiB) > 0.01 || l.Fit != "ok" || math.Abs(l.LazyGiB-10.73) > 0.01 {
		t.Fatalf("lazy: cpu %.2f ram %.2f vram %.2f (off %.2f) fit %s", l.CPUGiB, l.RAMGiB, l.VRAMGiB, e.VRAMGiB, l.Fit)
	}
	// A table CUDA can gather from needs no host copy.
	h.Tensors[0].Type, h.Tensors[0].Ne0 = 20, 256
	if g, _ = estimate([]*ggufHeader{h}, 0, 32768, "q8_0", 24, 10, p40+` -ot "per_layer_token_embd=CUDA0"`); g.RAMGiB > 2 {
		t.Fatalf("gatherable table: ram %.2f", g.RAMGiB)
	}
}

// --- validation and paths -----------------------------------------------------

func TestModelManager_PathTraversalRefused(t *testing.T) {
	root := t.TempDir()
	dir := config.ModelManagerDir{ID: "cold", Path: root}
	bad := [][2]string{
		{"../etc", "x.gguf"}, {"org/repo", "../../x.gguf"}, {"org/repo", "a/../../x.gguf"},
		{"org/repo", "/abs.gguf"}, {"org/..", "x.gguf"}, {"org/repo", "a\\b.gguf"}, {"org/repo", ""},
	}
	for _, c := range bad {
		if _, err := targetPath(dir, c[0], c[1]); err == nil {
			t.Errorf("accepted %v", c)
		}
	}
	// A symlink inside the root pointing outside must not be followed.
	t.Run("symlink", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "org"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "org", "repo")); err != nil {
			t.Skip("cannot create symlinks here:", err)
		}
		if _, err := targetPath(dir, "org/repo", "x.gguf"); err != errOutside {
			t.Fatalf("symlink escape: %v", err)
		}
	})
	p, err := targetPath(dir, "org/other", "sub/x-00001-of-00002.gguf")
	if err != nil || !strings.HasPrefix(p, root) {
		t.Fatalf("valid path: %q %v", p, err)
	}
}

func TestModelManager_ExtraFlagsAllowList(t *testing.T) {
	allowed := []string{"--reasoning", "-ot"}
	if err := validateExtra([]string{"--reasoning", "off", "-ot", "per_layer_token_embd.weight=CPU", "-1"}, allowed); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"--model", "/x"}, {"--port", "1"}, {"${env.HOME}"}, {"a;rm"}, {"$(id)"}, {"--host=0.0.0.0"}, {"x y"}} {
		if err := validateExtra(bad, allowed); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

const sampleConfig = `# top comment
healthCheckTimeout: 600

groups:
  # big models
  "large":
    swap: true
    exclusive: true
    members:
      - "a"
      - "b"
  "other":
    members: ["c"]

macros:
  "server-p40": >
    /bin/llama-server --port ${PORT}

models:
  # first model comment
  "a":
    cmd: |
      ${server-p40} --model /m/a.gguf
    ttl: 900
  "b":
    cmd: ${server-p40} --model /m/b.gguf
  "c":
    cmd: ${server-p40} --model /m/c.gguf
`

func TestModelManager_RemoveModelsKeepsRestOfFile(t *testing.T) {
	out, err := removeModels([]byte(sampleConfig+"\n# tail\nhooks: {}\n"), []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"first model comment", `"a":`, "/m/a.gguf", "ttl: 900", `- "a"`} {
		if strings.Contains(string(out), gone) {
			t.Fatalf("%q left in\n%s", gone, out)
		}
	}
	for _, kept := range []string{"# big models", `- "b"`, `"b":`, "/m/c.gguf", "# tail", "hooks: {}"} {
		if !strings.Contains(string(out), kept) {
			t.Fatalf("%q lost\n%s", kept, out)
		}
	}
	// Last model, followed by another top-level key.
	if out, err := removeModels([]byte(strings.Replace(sampleConfig, `["c"]`, `["a"]`, 1)+"hooks: {}\n"), []string{"c"}); err != nil || strings.Contains(string(out), "/m/c.gguf") || !strings.Contains(string(out), "hooks") {
		t.Fatalf("last model: %v\n%s", err, out)
	}
	// c is listed in a flow-style group: refused rather than rewritten.
	if _, err := removeModels([]byte(sampleConfig), []string{"c"}); err == nil {
		t.Fatal("flow-style group member removed")
	}
	// A preloaded model leaves the preload list with it.
	if out, err := removeModels([]byte(sampleConfig+"hooks:\n  on_startup:\n    preload:\n      - a\n      - b\n"), []string{"a"}); err != nil || strings.Contains(string(out), "- a\n") || !strings.Contains(string(out), "- b\n") {
		t.Fatalf("preload: %v\n%s", err, out)
	}
	if _, err := removeModels([]byte(sampleConfig), []string{"zz"}); err == nil {
		t.Fatal("unknown model accepted")
	}
}

func TestModelManager_RemoveModelsPreservesEmptySelectors(t *testing.T) {
	raw := []byte("models:\n  a:\n    cmd: llama-server ${PORT} -m /m/a.gguf\nselectors: {}\n")
	out, err := removeModels(raw, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "selectors: {}") {
		t.Fatalf("pre-existing empty selectors mapping was lost:\n%s", out)
	}
}

func TestModelManager_RemoveModelsDropsSelectorEmptiedByRemoval(t *testing.T) {
	raw := []byte("models:\n  a:\n    cmd: llama-server ${PORT} -m /m/a.gguf\nselectors:\n  fit-a:\n    strategy: fit\n    targets:\n      - a\n")
	out, err := removeModels(raw, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "fit-a:") {
		t.Fatalf("selector emptied by removal remains:\n%s", out)
	}
}

func TestModelManager_SetRoutingQuotesPoolNamesConsistently(t *testing.T) {
	raw := []byte("models:\n  a:\n    cmd: llama-server ${PORT} -m /m/a.gguf\n    capacities: {vram: 100}\n  b:\n    cmd: llama-server ${PORT} -m /m/b.gguf\n")
	out, err := setRouting(raw, routingRequest{Models: map[string]map[string]int64{
		"a": {"gpu,0": 12000},
		"b": {"gpu,0": 8000},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("invalid generated capacity YAML: %v\n%s", err, out)
	}
	for id, want := range map[string]int64{"a": 12000, "b": 8000} {
		if got := cfg.Models[id].Capacities["gpu,0"]; got != want {
			t.Errorf("model %s capacity gpu,0=%d, want %d\n%s", id, got, want, out)
		}
	}
}

func TestModelManager_InsertKeepsRestOfFile(t *testing.T) {
	p := &RegisterPlan{Name: "new-model", Group: "large", Cmd: "${server-p40} --model /m/n.gguf -c 8192", TTL: 600}
	out, diff, err := insertModel([]byte(sampleConfig), p, "note")
	if err != nil {
		t.Fatal(err)
	}
	// Every original line is still there, in order, unchanged.
	orig := strings.Split(sampleConfig, "\n")
	got := strings.Split(string(out), "\n")
	j := 0
	for _, l := range got {
		if j < len(orig) && l == orig[j] {
			j++
		}
	}
	if j != len(orig) {
		t.Fatalf("original line %d lost: %q\n%s", j, orig[j], out)
	}
	// Diff lines carry their line number in the new file.
	for _, dl := range strings.Split(strings.TrimSuffix(diff, "\n"), "\n") {
		num, _ := strconv.Atoi(strings.TrimSpace(dl[1:7]))
		if num < 1 || num > len(got) || got[num-1] != dl[8:] {
			t.Fatalf("diff line %q does not match new file", dl)
		}
	}
	if len(got)-len(orig) != 6 || !strings.Contains(diff, `"new-model"`) {
		t.Fatalf("unexpected additions (%d)\n%s", len(got)-len(orig), diff)
	}
	var parsed struct {
		Groups map[string]struct{ Members []string } `yaml:"groups"`
	}
	if err := yaml.Unmarshal(out, &parsed); err != nil || parsed.Groups["large"].Members[0] != "new-model" {
		t.Fatalf("members %v %v", parsed.Groups["large"].Members, err)
	}
	// Flow-style member lists are refused rather than rewritten.
	p.Group = "other"
	if _, _, err := insertModel([]byte(sampleConfig), p, "note"); err == nil {
		t.Fatal("flow style accepted")
	}
}

// --- HTTP: auth, cross-site, register end to end ----------------------------

type fakeRuntime struct {
	running        []string
	inflight       int
	runningConfigs map[string]config.ModelConfig
}

func (f *fakeRuntime) RunningModels() []string { return f.running }
func (f *fakeRuntime) InflightCount() int      { return f.inflight }
func (f *fakeRuntime) RunningModelConfigs() map[string]config.ModelConfig {
	return f.runningConfigs
}

func newTestManager(t *testing.T, enabled bool, keys []string) (*Manager, string, string, *fakeRuntime) {
	t.Helper()
	cfgDir := t.TempDir()
	models := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(sampleConfig), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelManager = config.ModelManagerConfig{
		Enabled: enabled, APIKeys: keys, AuditLog: filepath.Join(cfgDir, "audit.jsonl"),
		Dirs:      []config.ModelManagerDir{{ID: "cold", Path: models, Label: "HDD"}},
		Templates: map[string]config.ModelManagerTemplate{"p40": {Cmd: "${server-p40} --lazy-mode off", Group: "large"}},
	}.WithDefaults()
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if c, err := config.LoadConfig(cfgPath); err == nil {
			c.ModelManager = cfg.ModelManager
			m.Attach(c, rt)
		}
	})
	t.Cleanup(m.queue.closePersistence)
	m.Attach(cfg, rt)
	return m, cfgPath, models, rt
}

func call(m *Manager, method, path, key string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	r := httptest.NewRequest(method, path, rd)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("X-Manager-Key", key)
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	return w
}

func TestModelManager_AuthAndCrossSite(t *testing.T) {
	off, _, _, _ := newTestManager(t, true, nil)
	if c := call(off, "GET", "/api/manager/status", "x", nil, nil).Code; c != http.StatusForbidden {
		t.Fatalf("no keys configured: %d", c)
	}
	m, _, _, _ := newTestManager(t, true, []string{"secret"})
	cases := []struct {
		key  string
		hdr  map[string]string
		want int
	}{
		{"", nil, http.StatusUnauthorized},
		{"wrong", nil, http.StatusUnauthorized},
		{"secret", nil, http.StatusOK},
		{"secret", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"secret", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"secret", map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}, http.StatusOK},
	}
	for i, c := range cases {
		if got := call(m, "GET", "/api/manager/status", c.key, nil, c.hdr).Code; got != c.want {
			t.Errorf("case %d: got %d want %d", i, got, c.want)
		}
	}
	// POST without JSON content type is refused (no simple-form CSRF).
	r := httptest.NewRequest("POST", "/api/manager/download", strings.NewReader("repo=a"))
	r.Header.Set("X-Manager-Key", "secret")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form post: %d", w.Code)
	}
}

type testLogger struct{ lines []string }

func (l *testLogger) Infof(f string, a ...any) {
	l.lines = append(l.lines, "INFO "+fmt.Sprintf(f, a...))
}
func (l *testLogger) Warnf(f string, a ...any) {
	l.lines = append(l.lines, "WARN "+fmt.Sprintf(f, a...))
}

func TestModelManager_RegisterPreviewApply(t *testing.T) {
	m, cfgPath, models, rt := newTestManager(t, true, []string{"secret"})
	before, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	logger := &testLogger{}
	m.SetLogger(logger)
	defer func() {
		if len(logger.lines) == 0 || !strings.Contains(strings.Join(logger.lines, "\n"), "model manager: register") {
			t.Errorf("not in the llama-swap log: %q", logger.lines)
		}
	}()
	file := filepath.Join(models, "org", "repo", "m-Q4_K_M.gguf")
	_ = os.MkdirAll(filepath.Dir(file), 0o755)
	_ = os.WriteFile(file, []byte("x"), 0o644)
	req := RegisterRequest{Name: "new-model", Template: "p40", Dir: "cold", Repo: "org/repo", File: "m-Q4_K_M.gguf", Ctx: 8192, Aliases: []string{"new-model-thinking-off"}, ReasoningOffAliases: []string{"new-model-thinking-off"}}

	w := call(m, "POST", "/api/manager/register/preview", "secret", req, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("preview %d %s", w.Code, w.Body)
	}
	var plan RegisterPlan
	_ = json.Unmarshal(w.Body.Bytes(), &plan)
	if !strings.HasPrefix(plan.Cmd, "${server-p40} --lazy-mode off --model "+launchPath(file)) || !strings.Contains(plan.Cmd, "-c 8192") {
		t.Fatalf("cmd %q", plan.Cmd)
	}

	// Busy GPU: apply is deferred and the file is untouched.
	req.ConfigSHA, req.PlanSHA = plan.ConfigSHA, plan.PlanSHA
	rt.running = []string{"a"}
	if w := call(m, "POST", "/api/manager/register/apply", "secret", req, nil); w.Code != http.StatusConflict {
		t.Fatalf("apply while busy: %d", w.Code)
	}
	if b, _ := os.ReadFile(cfgPath); string(b) != sampleConfig {
		t.Fatal("config changed while busy")
	}
	rt.running = nil
	stale := req
	stale.ConfigSHA = "0"
	if w := call(m, "POST", "/api/manager/register/apply", "secret", stale, nil); w.Code != http.StatusConflict {
		t.Fatalf("stale sha: %d", w.Code)
	}
	// A plan other than the one previewed (here a different context) is refused.
	other := req
	other.Ctx = 4096
	if w := call(m, "POST", "/api/manager/register/apply", "secret", other, nil); w.Code != http.StatusConflict {
		t.Fatalf("unreviewed plan applied: %d", w.Code)
	}
	if w := call(m, "POST", "/api/manager/register/apply", "secret", req, nil); w.Code != http.StatusOK {
		t.Fatalf("apply %d %s", w.Code, w.Body)
	}
	if _, err := config.LoadConfig(cfgPath); err != nil {
		t.Fatalf("written config invalid: %v", err)
	}
	loaded, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	model := loaded.Models["new-model"]
	if !slices.Equal(model.Aliases, []string{"new-model-thinking-off"}) {
		t.Fatalf("aliases=%v", model.Aliases)
	}
	params, _, _ := model.Filters.SanitizedSetParamsByID("new-model-thinking-off")
	kwargs, ok := params["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("reasoning override missing: %#v", params)
	}
	backups, _ := filepath.Glob(cfgPath + ".bak-manager-*")
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != sampleConfig {
		t.Fatal("backup differs from original")
	}
	if fi, err := os.Stat(cfgPath); err != nil || fi.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("mode %v, was %v: %v", fi, before.Mode(), err)
	}

	// Free-form command parts are refused.
	bad := req
	bad.Name, bad.Extra = "otro", []string{"--model", "/etc/passwd"}
	if w := call(m, "POST", "/api/manager/register/preview", "secret", bad, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("bad extra: %d", w.Code)
	}
	// A file copied by hand outside <owner>/<repo>/ registers by its path on the disk.
	loose := filepath.Join(models, "ornith", "o-IQ4_XS.gguf")
	_ = os.MkdirAll(filepath.Dir(loose), 0o755)
	_ = os.WriteFile(loose, []byte("x"), 0o644)
	local := RegisterRequest{Name: "ornith", Template: "p40", Dir: "cold", File: "ornith/o-IQ4_XS.gguf", Ctx: 8192}
	if w := call(m, "POST", "/api/manager/register/preview", "secret", local, nil); w.Code != http.StatusOK || !slices.Contains(planArgs(t, w.Body.Bytes()), loose) {
		t.Fatalf("loose file: %d %s", w.Code, w.Body)
	}
	// A hand-copied name with spaces is accepted and quoted in the command.
	spaced := filepath.Join(models, "My Model.gguf")
	_ = os.WriteFile(spaced, []byte("x"), 0o644)
	local.Name, local.File = "spaced", "My Model.gguf"
	// One argument, so the spaced path was quoted.
	if w := call(m, "POST", "/api/manager/register/preview", "secret", local, nil); w.Code != http.StatusOK || !slices.Contains(planArgs(t, w.Body.Bytes()), spaced) {
		t.Fatalf("name with spaces: %d %s", w.Code, w.Body)
	}
	// A directory named like a model is not a model.
	_ = os.MkdirAll(filepath.Join(models, "dir.gguf"), 0o755)
	local.File = "dir.gguf"
	if w := call(m, "POST", "/api/manager/register/preview", "secret", local, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("directory registered: %d %s", w.Code, w.Body)
	}
	local.Name = "ornith"
	local.File = "../escape.gguf"
	if w := call(m, "POST", "/api/manager/register/preview", "secret", local, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("escape: %d", w.Code)
	}
	if audit, _ := os.ReadFile(filepath.Join(filepath.Dir(cfgPath), "audit.jsonl")); !bytes.Contains(audit, []byte(`"register"`)) || bytes.Contains(audit, []byte("secret")) {
		t.Fatalf("audit log: %s", audit)
	}
}

func TestModelManager_MergeReasoningRegistrationsKeepsOneProcess(t *testing.T) {
	configText := `modelManager:
  enabled: true
  apiKeys: [secret]
groups:
  large:
    members:
      - qwen-on
      - qwen-off
models:
  qwen-on:
    cmd: "/bin/llama-server --model /models/qwen.gguf -c 8192 --port 6001 --reasoning on"
    aliases: [qwen-base, qwen-chat]
    proxy: http://localhost:6001
    ttl: 60
  qwen-off:
    cmd: "/bin/llama-server --model /models/qwen.gguf -c 8192 --port 6002 --reasoning off"
    proxy: http://localhost:6002
    ttl: 60
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	defer m.queue.closePersistence()
	rt := &fakeRuntime{}
	m.Attach(cfg, rt)
	m.reload = func() {
		loaded, err := config.LoadConfig(path)
		if err == nil {
			m.Attach(loaded, rt)
		}
	}
	plan, err := m.planMerge([]byte(configText), cfg, mergeRequest{Canonical: "qwen-on", Others: []string{"qwen-off"}})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := m.loadCandidate(path, plan.raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Models) != 1 || merged.Models["qwen-on"].Cmd != "/bin/llama-server --model /models/qwen.gguf -c 8192 --port 6001" || !slices.Contains(merged.Models["qwen-on"].Aliases, "qwen-off") {
		t.Fatalf("merged models: %+v", merged.Models)
	}
	for _, alias := range []string{"qwen-base", "qwen-chat", "qwen-off"} {
		if owner, ok := merged.RealModelName(alias); !ok || owner != "qwen-on" {
			t.Fatalf("merged alias %s resolves to %q, found=%v", alias, owner, ok)
		}
	}
	params, _, _ := merged.Models["qwen-on"].Filters.SanitizedSetParamsByID("qwen-off")
	kwargs, ok := params["chat_template_kwargs"].(map[string]any)
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("reasoning off params: %#v", params)
	}
	if owner, ok := merged.RealModelName("qwen-off"); !ok || owner != "qwen-on" {
		t.Fatalf("alias owner=%q found=%v", owner, ok)
	}
	request := mergeRequest{Canonical: "qwen-on", Others: []string{"qwen-off"}}
	previewResponse := call(m, http.MethodPost, "/api/manager/merge/preview", "secret", request, nil)
	if previewResponse.Code != http.StatusOK {
		t.Fatalf("merge preview %d %s", previewResponse.Code, previewResponse.Body)
	}
	var reviewed mergePreview
	if err := json.Unmarshal(previewResponse.Body.Bytes(), &reviewed); err != nil {
		t.Fatal(err)
	}
	request.ConfigSHA, request.PlanSHA = reviewed.ConfigSHA, reviewed.PlanSHA
	applyResponse := call(m, http.MethodPost, "/api/manager/merge/apply", "secret", request, nil)
	if applyResponse.Code != http.StatusAccepted {
		t.Fatalf("merge apply %d %s", applyResponse.Code, applyResponse.Body)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		tasks := m.queue.list()
		if len(tasks) > 0 && tasks[0].State == TaskDone {
			break
		}
		if len(tasks) > 0 && tasks[0].State == TaskFailed {
			t.Fatalf("merge task failed: %+v", tasks[0])
		}
		time.Sleep(time.Millisecond)
	}
	if tasks := m.queue.list(); len(tasks) == 0 || tasks[0].State != TaskDone {
		t.Fatalf("merge task did not finish: %+v", tasks)
	}
	after, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"qwen-base", "qwen-chat", "qwen-off"} {
		if owner, ok := after.RealModelName(alias); !ok || owner != "qwen-on" {
			t.Fatalf("saved alias %s resolves to %q, found=%v", alias, owner, ok)
		}
	}
}

func TestModelManager_MergeRejectsProcessSettingsDifference(t *testing.T) {
	configText := `groups:
  large:
    members: [a, b]
models:
  a:
    cmd: "/bin/llama --model /models/q.gguf -c 8192 --reasoning on"
    proxy: http://127.0.0.1:8080
  b:
    cmd: "/bin/llama --model /models/q.gguf -c 4096 --reasoning off"
    proxy: http://127.0.0.1:8080
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(configText), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	defer m.queue.closePersistence()
	if _, err := m.planMerge([]byte(configText), cfg, mergeRequest{Canonical: "a", Others: []string{"b"}}); err == nil || !strings.Contains(err.Error(), "process settings differ") {
		t.Fatalf("different context accepted: %v", err)
	}
}

func TestModelManager_MergeIgnoresExpandedAutomaticPortChangesInOtherModels(t *testing.T) {
	raw := []byte(`models:
  a:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 --port ${PORT} --reasoning on"
    proxy: "http://localhost:${PORT}"
  b:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 --port ${PORT} --reasoning off"
    proxy: "http://localhost:${PORT}"
  c:
    cmd: "/bin/llama-server -m /m/c.gguf -c 8192 --listen-port ${PORT}"
    proxy: "http://localhost:${PORT}"
  d:
    cmd: "/bin/llama-server -m /m/d.gguf -c 8192 --port ${PORT}"
    proxy: "http://localhost:${PORT}"
`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	defer m.queue.closePersistence()
	if _, err := m.planMerge(raw, cfg, mergeRequest{Canonical: "a", Others: []string{"b"}}); err != nil {
		t.Fatalf("merge rejected unrelated automatic ports: %v", err)
	}
}

func TestModelManager_MergeKeepsLargestReservationAndCanonicalDisplayFields(t *testing.T) {
	raw := []byte(`models:
  a:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 --reasoning on"
    proxy: http://127.0.0.1:8080
    name: Canonical
    description: Keep this description
    ttl: 30
    placement: {singleMiB: 12000, protected: true}
  b:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 --reasoning off"
    proxy: http://127.0.0.1:8080
    name: Variant
    description: Other description
    ttl: 60
    placement: {singleMiB: 15000, protected: true}
`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	defer m.queue.closePersistence()
	plan, err := m.planMerge(raw, cfg, mergeRequest{Canonical: "a", Others: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := m.loadCandidate(path, plan.raw)
	if err != nil {
		t.Fatal(err)
	}
	model := merged.Models["a"]
	if model.Placement == nil || model.Placement.SingleMiB != 15000 || model.Name != "Canonical" || model.Description != "Keep this description" || model.UnloadAfter != 30 {
		t.Fatalf("merged canonical settings = %+v", model)
	}
}

func TestModelManager_MergePreviewUsesExpandedParallelSlotMacro(t *testing.T) {
	raw := []byte(`macros:
  SLOTS: "8"
models:
  a:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 -np ${SLOTS} --reasoning on"
    proxy: http://127.0.0.1:8080
  b:
    cmd: "/bin/llama-server -m /m/shared.gguf -c 8192 -np ${SLOTS} --reasoning off"
    proxy: http://127.0.0.1:8080
`)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m := New(path, "", nil)
	defer m.queue.closePersistence()
	plan, err := m.planMerge(raw, cfg, mergeRequest{Canonical: "a", Others: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	if plan.ParallelSlots != 8 {
		t.Fatalf("parallel slots = %d, want 8", plan.ParallelSlots)
	}
}

func TestModelManager_ModelAssetFilesListsDeclaredCommandAssetsOnly(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	vae := filepath.Join(root, "vae.safetensors")
	textEncoder := filepath.Join(root, "text-encoder.gguf")
	if err := os.WriteFile(vae, []byte("vae"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(textEncoder, []byte("encoder"), 0600); err != nil {
		t.Fatal(err)
	}
	escaped := filepath.Join(outside, "secret.bin")
	if err := os.WriteFile(escaped, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	files, size := modelAssetFiles("server --vae "+vae+" --t5xxl "+textEncoder+" --llm "+escaped, []config.ModelManagerDir{{ID: "assets", Path: root, Kind: "assets"}})
	if !slices.Equal(files, []string{textEncoder, vae}) || size != 10 {
		t.Fatalf("asset set = %v, %d bytes", files, size)
	}
}

func TestModelManager_ModelAssetFolderAndFilesInUseIdentity(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	folder := filepath.Join(root, "weights")
	if err := os.MkdirAll(filepath.Join(folder, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(folder, "a.safetensors")
	b := filepath.Join(folder, "nested", "b.gguf")
	if err := os.WriteFile(a, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("bb"), 0600); err != nil {
		t.Fatal(err)
	}
	escaped := filepath.Join(outside, "outside.bin")
	if err := os.WriteFile(escaped, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(escaped, filepath.Join(folder, "escape")); err != nil {
		t.Fatal(err)
	}
	files, size := modelAssetFiles("server --models "+folder, []config.ModelManagerDir{{ID: "assets", Path: root, Kind: "assets"}})
	if !slices.Equal(files, []string{a, b}) || size != 3 {
		t.Fatalf("asset folder = %v, %d", files, size)
	}
	hard := filepath.Join(root, "hardlink")
	if err := os.Link(a, hard); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"one": {Cmd: "server --vae " + a},
		"two": {Cmd: "server --llm " + hard + " --models " + folder},
	}}
	used, unverified := filesInUse(cfg)
	identity := identityOf(a, mustStat(t, a))
	if got := used[identity]; !slices.Equal(got, []string{"one", "two"}) {
		t.Fatalf("hardlink users = %v", got)
	}
	if len(unverified) != 0 {
		t.Fatalf("unverified paths = %v", unverified)
	}
	if got := used[identityOf(escaped, mustStat(t, escaped))]; !slices.Equal(got, []string{"two"}) {
		t.Fatalf("symlink target users = %v", got)
	}
}

func TestModelManager_FilesInUseStopsDirectorySymlinkCycleAndReportsUnreadablePaths(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "models")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(folder, "weights.bin")
	if err := os.WriteFile(model, []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(folder, "back")); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing.gguf")
	blocker := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(blocker, "hidden.gguf")
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {Cmd: "server --models " + folder + " --vae " + missing + " --mmproj " + unreadable}}}
	done := make(chan struct{})
	go func() { filesInUse(cfg); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("directory symlink cycle did not terminate")
	}
	used, unverified := filesInUse(cfg)
	if !slices.Contains(used[identityOf(model, mustStat(t, model))], "m") {
		t.Fatal("folder model file was not marked in use")
	}
	if slices.Contains(unverified, missing) {
		t.Fatalf("missing path marked unverified = %v", unverified)
	}
	if !slices.Contains(unverified, unreadable) {
		t.Fatalf("unverified paths = %v", unverified)
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// --- downloads ----------------------------------------------------------------

func TestModelManager_DownloadResumesAndVerifies(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789"), 50000)
	sum := sha256.Sum256(payload)
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		http.ServeContent(w, r, "f", fileTime, bytes.NewReader(payload))
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	dest := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(partialPath(dest, srv.URL+"/f"), payload[:123456], 0o644); err != nil {
		t.Fatal(err)
	}
	var last int64
	err := downloadFile(context.Background(), c, srv.URL+"/f", dest, int64(len(payload)), hex.EncodeToString(sum[:]), func(n int64) { last = n })
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	seen := slices.Clone(ranges)
	mu.Unlock()
	if len(seen) == 0 || seen[0] != "bytes=123456-" || last != int64(len(payload)) {
		t.Fatalf("ranges %v last %d", seen, last)
	}
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, payload) {
		t.Fatal("content differs")
	}

	// A wrong checksum keeps the data aside instead of installing it.
	dest2 := filepath.Join(t.TempDir(), "m.gguf")
	err = downloadFile(context.Background(), c, srv.URL+"/f", dest2, int64(len(payload)), strings.Repeat("0", 64), func(int64) {})
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("bad sum: %v", err)
	}
	if _, err := os.Stat(dest2); err == nil {
		t.Fatal("corrupt file installed")
	}
	bad, _ := filepath.Glob(partialPath(dest2, srv.URL+"/f") + ".bad-*")
	if len(bad) != 1 {
		t.Fatalf("bad part kept: %v", bad)
	}
}

func TestDownloadRetriesPrematureEOFWithRangeFromSavedBytes(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	sum := sha256.Sum256(data)
	var ranges []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data[:400])
			return
		}
		if r.Header.Get("Range") != "bytes=400-" {
			t.Errorf("retry range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 400-999/1000")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[400:])
	}))
	defer srv.Close()
	client := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	dest := filepath.Join(t.TempDir(), "model.gguf")
	if err := downloadFile(context.Background(), client, srv.URL+"/model", dest, int64(len(data)), hex.EncodeToString(sum[:]), func(int64) {}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !slices.Equal(ranges, []string{"bytes=0-", "bytes=400-"}) {
		t.Fatalf("calls=%d ranges=%v", calls, ranges)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("download differs: %v", err)
	}
}

func TestDownloadRestartsWhenServerIgnoresRange(t *testing.T) {
	data := []byte("correct-payload")
	sum := sha256.Sum256(data)
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges = append(ranges, r.Header.Get("Range"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	client := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	dest := filepath.Join(t.TempDir(), "model.gguf")
	part := partialPath(dest, srv.URL+"/model")
	if err := os.WriteFile(part, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := downloadFile(context.Background(), client, srv.URL+"/model", dest, int64(len(data)), hex.EncodeToString(sum[:]), func(int64) {}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) || !slices.Equal(ranges, []string{"bytes=5-"}) {
		t.Fatalf("download=%q ranges=%v err=%v", got, ranges, err)
	}
}

func TestDownloadQuarantinesCorruptPartial(t *testing.T) {
	data := []byte("correct-payload")
	sum := sha256.Sum256(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=5-" {
			t.Errorf("Range=%q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 5-14/15")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[5:])
	}))
	defer srv.Close()
	client := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	dest := filepath.Join(t.TempDir(), "model.gguf")
	part := partialPath(dest, srv.URL+"/model")
	if err := os.WriteFile(part, []byte("wrong"), 0600); err != nil {
		t.Fatal(err)
	}
	err := downloadFile(context.Background(), client, srv.URL+"/model", dest, int64(len(data)), hex.EncodeToString(sum[:]), func(int64) {})
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("corrupt partial accepted: %v", err)
	}
	if matches, _ := filepath.Glob(part + ".bad-*"); len(matches) != 1 {
		t.Fatalf("corrupt partial was not quarantined: %v", matches)
	}
}

func TestModelManager_RemoteHeaderUsesRanges(t *testing.T) {
	data := fixtureModel(t)
	data = append(data, make([]byte, 4<<20)...) // big body that must not be fetched
	var served atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			t.Error("request without Range")
		}
		cw := &countWriter{ResponseWriter: w, n: &served}
		http.ServeContent(cw, r, "f", fileTime, bytes.NewReader(data))
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	h, err := c.remoteHeader(context.Background(), "org/repo", strings.Repeat("a", 40), "m.gguf", int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if h.Arch != "test" || served.Load() > 1<<20 {
		t.Fatalf("arch %q served %d bytes", h.Arch, served.Load())
	}

	// A server that answers with other bytes than those asked for is refused.
	shifted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 8-15/%d", len(data)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[8:16])
	}))
	defer shifted.Close()
	c = &hfClient{base: shifted.URL, token: func() string { return "" }, http: shifted.Client()}
	if _, err := c.remoteHeader(context.Background(), "org/repo", strings.Repeat("a", 40), "m.gguf", int64(len(data))); err == nil || !strings.Contains(err.Error(), "Content-Range") {
		t.Fatalf("shifted range accepted: %v", err)
	}
}

type countWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return c.ResponseWriter.Write(p)
}

func TestModelManager_RepoInfoGroupsShards(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sha":"`+strings.Repeat("b", 40)+`","siblings":[
		 {"rfilename":"Q4/m-Q4-00002-of-00002.gguf","size":20},
		 {"rfilename":"Q4/m-Q4-00001-of-00002.gguf","size":10,"lfs":{"sha256":"aa"}},
		 {"rfilename":"m-Q8.gguf","size":50},
		 {"rfilename":"mmproj-F16.gguf","size":5},
		 {"rfilename":"../evil.gguf","size":1},
		 {"rfilename":"README.md","size":1}]}`)
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	info, err := c.repoInfo(context.Background(), "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, q := range info.Quants {
		names = append(names, q.Name+":"+strconv.FormatInt(q.Size, 10))
	}
	if got := strings.Join(names, ","); got != "Q4/m-Q4:30,m-Q8:50,mmproj-F16:5" {
		t.Fatalf("quants %s", got)
	}
	if info.Quants[0].Files[0] != "Q4/m-Q4-00001-of-00002.gguf" {
		t.Fatalf("shard order %v", info.Quants[0].Files)
	}
	if _, err := c.repoInfo(context.Background(), "../x"); err == nil {
		t.Fatal("bad repo accepted")
	}
}

func TestModelManager_RepoInfoNamesCompleteSets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sha":"`+strings.Repeat("b", 40)+`","siblings":[
		 {"rfilename":"m-00001-of-00002.gguf","size":10},
		 {"rfilename":"m-00002-of-00002.gguf","size":10},
		 {"rfilename":"m-00001-of-00003.gguf","size":10},
		 {"rfilename":"n.gguf","size":5},
		 {"rfilename":"n-00001-of-00002.gguf","size":10},
		 {"rfilename":"n-00002-of-00002.gguf","size":10},
		 {"rfilename":"U-00001-of-00002.GGUF","size":10},
		 {"rfilename":"U-00002-of-00002.GGUF","size":10}]}`)
	}))
	defer srv.Close()
	c := &hfClient{base: srv.URL, token: func() string { return "" }, http: srv.Client()}
	info, err := c.repoInfo(context.Background(), "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, q := range info.Quants {
		names = append(names, q.Name)
	}
	slices.Sort(names)
	if got := strings.Join(names, ","); got != "U,m,n,n (split 00002)" {
		t.Fatalf("an incomplete set renamed a complete one, or two sets share a name: %s", got)
	}
	for _, q := range info.Quants {
		if q.Name == "U" && !slices.Equal(q.Files, []string{"U-00001-of-00002.GGUF", "U-00002-of-00002.GGUF"}) {
			t.Fatalf("uppercase shards not grouped: %v", q.Files)
		}
	}
	w := httptest.NewRecorder()
	if sameRevision(w, info, strings.Repeat("c", 40)) || w.Code != http.StatusConflict {
		t.Fatal("selection from another revision accepted")
	}
	if !sameRevision(httptest.NewRecorder(), info, info.SHA) {
		t.Fatal("selection from the listed revision rejected")
	}
}

var fileTime = time.Unix(0, 0)

// cmdYAML is a model command for path as a YAML scalar, path quoted as one
// argument when it holds spaces.
// savedArgs returns the decoded command arguments of model id in the config
// at cfgPath; raw text would hold escaped Windows paths.
func savedArgs(t *testing.T, cfgPath, id string) []string {
	t.Helper()
	c, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	args, err := config.SanitizeCommand(c.Models[id].Cmd)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

// planArgs decodes a preview and returns its command arguments.
func planArgs(t *testing.T, body []byte) []string {
	t.Helper()
	var plan RegisterPlan
	if err := json.Unmarshal(body, &plan); err != nil {
		t.Fatal(err)
	}
	args, err := config.SanitizeCommand(plan.Cmd)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func cmdYAML(path string) string {
	return strconv.Quote("llama-server --port ${PORT} --model " + launchPath(path))
}

func TestModelManager_ShardsPresent(t *testing.T) {
	d := t.TempDir()
	first := filepath.Join(d, "m-00001-of-00003.gguf")
	for _, n := range []string{"m-00001-of-00003.gguf", "m-00003-of-00003.gguf"} {
		_ = os.WriteFile(filepath.Join(d, n), nil, 0o644)
	}
	if err := shardsPresent(first); err == nil || !strings.Contains(err.Error(), "00002") {
		t.Fatalf("missing shard not reported: %v", err)
	}
	_ = os.WriteFile(filepath.Join(d, "m-00002-of-00003.gguf"), nil, 0o644)
	if err := shardsPresent(first); err != nil {
		t.Fatal(err)
	}
	if err := shardsPresent(filepath.Join(d, "m-00002-of-00003.gguf")); err == nil {
		t.Fatal("non-first shard accepted")
	}
}

func TestModelManager_RawTemplateKeepsMacros(t *testing.T) {
	raw := []byte(sampleConfig + "modelManager:\n  templates:\n    p40:\n      cmd: |\n        ${server-p40}\n        --lazy-mode off\n")
	if got := rawTemplateCmd(raw, "p40", "/bin/llama-server --port 5800 --lazy-mode off"); got != "${server-p40}\n--lazy-mode off" {
		t.Fatalf("got %q", got)
	}
	if got := rawTemplateCmd([]byte(sampleConfig), "p40", "/bin/x  -a"); got != "/bin/x  -a" {
		t.Fatalf("fallback %q", got)
	}
}

// --- local files: delete and move between dirs --------------------------------

func TestModelManager_DeleteAndMoveLocal(t *testing.T) {
	a, b, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	reg := filepath.Join(a, "org", "repo", "m.gguf")
	split := filepath.Join(a, "org", "other", "s-00001-of-00002.gguf")
	for _, f := range []string{reg, split, strings.Replace(split, "00001-of", "00002-of", 1)} {
		_ = os.MkdirAll(filepath.Dir(f), 0o755)
		if err := os.WriteFile(f, []byte("weights"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	yamlCfg := fmt.Sprintf(`models:
  "m1":
    cmd: %s
modelManager:
  enabled: true
  apiKeys: [secret]
  auditLog: %s
  dirs:
    - {id: a, path: %s}
    - {id: b, path: %s}
`, cmdYAML(reg), filepath.Join(cfgDir, "audit.jsonl"), a, b)
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if c, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(c, rt)
		}
	})
	m.reload()

	foundSplit := false
	for _, lm := range scanLocal(m.cfgForTest()) {
		if lm.Path == split {
			foundSplit = true
		}
		if lm.Path == split && (lm.Parts != 2 || lm.Size != 14 || lm.Missing != 0) {
			t.Fatalf("split listed as %+v", lm)
		}
	}
	if !foundSplit {
		t.Fatal("missing split model")
	}
	if w := call(m, "POST", "/api/manager/local/delete", "secret", localRequest{Dir: "a", Path: reg}, nil); w.Code != http.StatusConflict {
		t.Fatalf("delete registered: %d %s", w.Code, w.Body)
	}
	if w := call(m, "POST", "/api/manager/local/delete", "secret", localRequest{Dir: "a", Path: filepath.Join(a, "..", "x.gguf")}, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("delete outside dir: %d", w.Code)
	}
	if w := call(m, "POST", "/api/manager/local/delete", "secret", localRequest{Dir: "a", Path: split}, nil); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(a, "org", "other")); !os.IsNotExist(err) {
		t.Fatal("shards or their empty dir left behind")
	}

	// Moving a registered model copies it, repoints the config, reloads and
	// only then removes the source.
	w := call(m, "POST", "/api/manager/local/move", "secret", localRequest{Dir: "a", Path: reg, To: "b"}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("move: %d %s", w.Code, w.Body)
	}
	var task Task
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	for i := 0; i < 100; i++ {
		for _, x := range m.queue.list() {
			if x.ID == task.ID {
				task = x
			}
		}
		if task.State != TaskQueued && task.State != TaskRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	moved := filepath.Join(b, "org", "repo", "m.gguf")
	if args := savedArgs(t, cfgPath, "m1"); task.State != TaskDone || !slices.Contains(args, moved) || slices.Contains(args, reg) {
		t.Fatalf("task %s %s; command %q", task.State, task.Error, args)
	}
	if _, err := os.Stat(reg); !os.IsNotExist(err) {
		t.Fatal("source kept after move")
	}
	if data, err := os.ReadFile(moved); err != nil || string(data) != "weights" {
		t.Fatalf("target %q %v", data, err)
	}

	// Deleting a registered model removes it from the config first.
	if w := call(m, "POST", "/api/manager/local/delete", "secret", localRequest{Dir: "b", Path: moved}, nil); w.Code != http.StatusConflict {
		t.Fatalf("delete registered without unregister: %d", w.Code)
	}
	w = call(m, "POST", "/api/manager/local/delete", "secret", localRequest{Dir: "b", Path: moved, Unregister: true}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("delete registered: %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	for i := 0; i < 100 && (task.State == TaskQueued || task.State == TaskRunning); i++ {
		time.Sleep(50 * time.Millisecond)
		for _, x := range m.queue.list() {
			if x.ID == task.ID {
				task = x
			}
		}
	}
	raw, _ := os.ReadFile(cfgPath)
	if task.State != TaskDone || strings.Contains(string(raw), "m1") {
		t.Fatalf("task %s %s; config:\n%s", task.State, task.Error, raw)
	}
	if _, err := os.Stat(moved); !os.IsNotExist(err) {
		t.Fatal("file kept after delete")
	}
}

func TestModelManager_MoveAssetSetUpdatesAllPathsInOneConfigChange(t *testing.T) {
	source, target, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	vae, textEncoder := filepath.Join(source, "vae.safetensors"), filepath.Join(source, "nested", "text.safetensors")
	if err := os.MkdirAll(filepath.Dir(textEncoder), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vae, []byte("vae"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(textEncoder, []byte("encoder"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	raw := fmt.Sprintf(`models:
  image:
    cmd: "/bin/true --port ${PORT} --models %s"
  shared:
    cmd: "/bin/true --port ${PORT} --vae %s"
modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: assets, path: %s, kind: assets}
    - {id: target, path: %s, kind: assets}
`, source, vae, source, target)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if cfg, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(cfg, rt)
		}
	})
	defer m.queue.closePersistence()
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	w := call(m, http.MethodPost, "/api/manager/local/move", "secret", localRequest{Dir: "assets", Path: vae, To: "target", Paths: []string{vae, textEncoder}}, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "shared") {
		t.Fatalf("shared asset move = %d %s", w.Code, w.Body)
	}
	updated, err := removeModels([]byte(raw), []string{"shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	w = call(m, http.MethodPost, "/api/manager/local/move", "secret", localRequest{Dir: "assets", Path: vae, To: "target", Paths: []string{vae, textEncoder}}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("move: %d %s", w.Code, w.Body)
	}
	var task Task
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		list := m.queue.list()
		if len(list) > 0 && list[0].State == TaskDone {
			break
		}
		if len(list) > 0 && list[0].State == TaskFailed {
			t.Fatalf("move failed: %+v", list[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tasks := m.queue.list(); len(tasks) == 0 || tasks[0].State != TaskDone {
		t.Fatalf("move did not finish: %+v", tasks)
	}
	newText := filepath.Join(target, "nested", "text.safetensors")
	model, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(model.Models["image"].Cmd, "--models "+target) || strings.Contains(model.Models["image"].Cmd, source) {
		t.Fatalf("asset command not fully repointed: %s", model.Models["image"].Cmd)
	}
	if _, err := os.Stat(vae); !os.IsNotExist(err) {
		t.Fatal("source VAE remains after successful move")
	}
	if _, err := os.Stat(newText); err != nil {
		t.Fatalf("text encoder not moved: %v", err)
	}
}

func TestModelManager_DeleteAssetSetRejectsSharedAndDeletesCompleteSet(t *testing.T) {
	assets, cfgDir := t.TempDir(), t.TempDir()
	modelsDir := filepath.Join(assets, "weights")
	if err := os.Mkdir(modelsDir, 0700); err != nil {
		t.Fatal(err)
	}
	parts := []string{filepath.Join(modelsDir, "part-a.gguf"), filepath.Join(modelsDir, "part-b.gguf"), filepath.Join(assets, "vae.safetensors")}
	for _, file := range parts {
		if err := os.WriteFile(file, []byte("weights"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	raw := fmt.Sprintf(`models:
  image:
    cmd: "/bin/true --port ${PORT} --models %s --vae %s"
  shared:
    cmd: "/bin/true --port ${PORT} --vae %s"
modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: assets, path: %s, kind: assets}
`, modelsDir, parts[2], parts[2], assets)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if cfg, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(cfg, rt)
		}
	})
	defer m.queue.closePersistence()
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	local := scanLocal(cfg)
	var image LocalModel
	for _, item := range local {
		if slices.Equal(item.Registered, []string{"image"}) {
			image = item
		}
	}
	if len(image.Paths) != len(parts) {
		t.Fatalf("asset set listing = %+v", image)
	}
	w := call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{Dir: "assets", Path: image.Path, Paths: image.Paths, Unregister: true}, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "shared") {
		t.Fatalf("shared asset delete = %d %s", w.Code, w.Body)
	}
	updated, err := removeModels([]byte(raw), []string{"shared"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	w = call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{Dir: "assets", Path: image.Path, Paths: image.Paths[:1], Unregister: true}, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "every file") {
		t.Fatalf("incomplete asset delete = %d %s", w.Code, w.Body)
	}
	w = call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{Dir: "assets", Path: image.Path, Paths: image.Paths, Unregister: true}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("complete asset delete = %d %s", w.Code, w.Body)
	}
	var task Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(task.ID)
		if ok && (current.State == TaskDone || current.State == TaskFailed) {
			task = current
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if task.State != TaskDone {
		t.Fatalf("delete task = %+v", task)
	}
	for _, file := range parts {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("asset remains %s: %v", file, err)
		}
	}
}

func TestModelManager_DeleteGGUFUsedByTwoEntries(t *testing.T) {
	disk, cfgDir := t.TempDir(), t.TempDir()
	model := filepath.Join(disk, "model.gguf")
	if err := os.WriteFile(model, []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	raw := fmt.Sprintf(`models:
  normal:
    cmd: "/bin/true --port ${PORT} --model %s"
    aliases: [normal-chat, normal-base]
  reasoning:
    cmd: "/bin/true --port ${PORT} --model %s --reasoning"
    aliases: [reasoning-chat]
modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: models, path: %s}
`, model, model, disk)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		if cfg, err := config.LoadConfig(cfgPath); err == nil {
			m.Attach(cfg, rt)
		}
	})
	defer m.queue.closePersistence()
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	m.Attach(cfg, rt)
	w := call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{Dir: "models", Path: model}, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "normal, reasoning") {
		t.Fatalf("delete without unregister = %d %s", w.Code, w.Body)
	}
	w = call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{Dir: "models", Path: model, Unregister: true}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("delete with unregister = %d %s", w.Code, w.Body)
	}
	var task Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current, ok := m.queue.get(task.ID)
		if ok && (current.State == TaskDone || current.State == TaskFailed) {
			task = current
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if task.State != TaskDone {
		t.Fatalf("delete task = %+v", task)
	}
	if _, err := os.Stat(model); !os.IsNotExist(err) {
		t.Fatalf("GGUF remains: %v", err)
	}
	cfg, err = config.LoadConfig(cfgPath)
	if err != nil || len(cfg.Models) != 0 {
		t.Fatalf("registered entries remain: models=%v err=%v", cfg.Models, err)
	}
	for _, alias := range []string{"normal-chat", "normal-base", "reasoning-chat"} {
		if owner, found := cfg.RealModelName(alias); found {
			t.Fatalf("removed alias %s still resolves to %s", alias, owner)
		}
	}
}

func TestModelManager_DeleteGGUFUsedByRunningModelWithoutVisiblePID(t *testing.T) {
	disk, cfgDir := t.TempDir(), t.TempDir()
	model := filepath.Join(disk, "model.gguf")
	if err := os.WriteFile(model, []byte("weights"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	raw := fmt.Sprintf(`models:
  active:
    cmd: "/bin/llama-server --model %s --port ${PORT}"
modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: models, path: %s}
`, model, disk)
	if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{running: []string{"active"}}
	m := New(cfgPath, "", nil)
	t.Cleanup(m.queue.closePersistence)
	m.Attach(cfg, rt)

	response := call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{
		Dir: "models", Path: model, Unregister: true,
	}, nil)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "running model") {
		t.Fatalf("delete of open GGUF = %d %s, want conflict", response.Code, response.Body)
	}
	if _, err := os.Stat(model); err != nil {
		t.Fatalf("running server's GGUF was removed: %v", err)
	}
}

func TestModelManager_UnusedDeleteRefusesFilesUsedByLoadedModels(t *testing.T) {
	for _, mode := range []string{"endpoint", "removeUnused"} {
		t.Run(mode, func(t *testing.T) {
			disk, cfgDir := t.TempDir(), t.TempDir()
			model := filepath.Join(disk, "model.gguf")
			if err := os.WriteFile(model, []byte("weights"), 0600); err != nil {
				t.Fatal(err)
			}
			cfgPath := filepath.Join(cfgDir, "config.yaml")
			raw := fmt.Sprintf(`modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: models, path: %q}
`, disk)
			if err := os.WriteFile(cfgPath, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadConfig(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			rt := &fakeRuntime{
				running: []string{"removed-model"},
				runningConfigs: map[string]config.ModelConfig{
					"removed-model": {Cmd: "/bin/llama-server --model " + model},
				},
			}
			m := New(cfgPath, "", nil)
			t.Cleanup(m.queue.closePersistence)
			m.Attach(cfg, rt)

			if mode == "endpoint" {
				response := call(m, http.MethodPost, "/api/manager/local/delete", "secret", localRequest{
					Dir: "models", Path: model,
				}, nil)
				if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "running model") {
					t.Fatalf("delete of loaded model file = %d %s, want conflict", response.Code, response.Body)
				}
			} else {
				lm, err := resolveLocalSet(cfg.ModelManager, "models", model, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.removeUnused(context.Background(), lm); err == nil || !strings.Contains(err.Error(), "running model") {
					t.Fatalf("removeUnused error = %v, want running-model refusal", err)
				}
			}
			if _, err := os.Stat(model); err != nil {
				t.Fatalf("loaded model's file was removed: %v", err)
			}
		})
	}
}

func TestModelManager_ConfigWith17PlacementModelsLoadsCompletely(t *testing.T) {
	var raw strings.Builder
	raw.WriteString("models:\n")
	for i := 1; i <= 17; i++ {
		fmt.Fprintf(&raw, `  model-%02d:
    cmd: "/bin/llama-server --model /models/model-%02d.gguf --port ${PORT}"
    aliases: [alias-%02d]
    placement:
      singleMiB: 1024
`, i, i, i)
	}
	raw.WriteString(`routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - {uuid: GPU-11111111-1111-1111-1111-111111111111, capacityMiB: 24000}
`)
	cfg, err := config.LoadConfigFromReader(strings.NewReader(raw.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Models) != 17 {
		t.Fatalf("loaded %d models, want 17", len(cfg.Models))
	}
	for i := 1; i <= 17; i++ {
		id := fmt.Sprintf("model-%02d", i)
		alias := fmt.Sprintf("alias-%02d", i)
		model, ok := cfg.Models[id]
		if !ok || model.Placement == nil || model.Placement.SingleMiB != 1024 {
			t.Fatalf("model %s missing or invalid: %+v", id, model)
		}
		if owner, ok := cfg.RealModelName(alias); !ok || owner != id {
			t.Fatalf("alias %s resolves to %q, found=%v", alias, owner, ok)
		}
	}
}

func (m *Manager) cfgForTest() config.Config { c, _ := m.state(); return c }

// --- settings, detected memory, local disks -----------------------------------

const managerConfig = `models:
  "m":
    cmd: llama-server --port ${PORT} --model /m/a.gguf
# manager below
modelManager:
  enabled: true
  apiKeys: ['${env.K}'] # kept
  dirs:
    - {id: a, label: A, path: /m}
  vramGiB: 24
  templates:
    t:
      cmd: '${x} -ngl 99'
      kvTypes: [q8_0]

# next
hooks: {}
`

func TestModelManager_ReplaceSettingsKeepsHiddenTemplates(t *testing.T) {
	// "frag" has its command in a -config-dir file, so the form does not show
	// it; its TTL override in the primary must survive a RAM-only save.
	raw := strings.Replace(managerConfig, "      kvTypes: [q8_0]\n", "      kvTypes: [q8_0]\n    frag:\n      ttl: 120\n", 1)
	s := settings{RAMGiB: 16, Templates: map[string]config.ModelManagerTemplate{"t": {Cmd: "${x} -ngl 99", Group: "g", TTL: 30, DefaultCtx: 4096, MaxCtx: 8192, KVTypes: []string{"q8_0"}}}}
	out, err := replaceSettings([]byte(raw), s)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ModelManager struct {
			Templates map[string]map[string]any `yaml:"templates"`
		} `yaml:"modelManager"`
	}
	if err := yaml.Unmarshal(out, &got); err != nil || got.ModelManager.Templates["frag"]["ttl"] != 120 || got.ModelManager.Templates["t"]["ttl"] != 30 {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestModelManager_ReplaceSettingsKeepsRestOfFile(t *testing.T) {
	s := settings{Dirs: []config.ModelManagerDir{{ID: "a", Label: "A", Path: "/m"}, {ID: "b", Label: "B", Path: "/n"}},
		FreeMarginPercent: 5, AllowedFlags: []string{"--reasoning"},
		Templates: map[string]config.ModelManagerTemplate{"t": {Cmd: "${x} -ngl 99 -ot a=CUDA0", MaxCtx: 131072, KVTypes: []string{"q8_0", "f16"}}}}
	out, err := replaceSettings([]byte(managerConfig), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, kept := range []string{"# manager below\nmodelManager:\n", "apiKeys: ['${env.K}'] # kept", "  enabled: true\n", "\n\n# next\nhooks: {}\n", "models:\n  \"m\":"} {
		if !strings.Contains(string(out), kept) {
			t.Fatalf("%q lost:\n%s", kept, out)
		}
	}
	var got struct {
		ModelManager settings `yaml:"modelManager"`
	}
	// allowedFlags and template commands are read-only here and stay as
	// the file has them.
	want := s
	want.AllowedFlags = nil
	want.Templates = map[string]config.ModelManagerTemplate{"t": {Cmd: "${x} -ngl 99", MaxCtx: 131072, KVTypes: []string{"q8_0", "f16"}}}
	if err := yaml.Unmarshal(out, &got); err != nil || !reflect.DeepEqual(got.ModelManager, want) {
		t.Fatalf("%v\n%+v\n%s", err, got.ModelManager, out)
	}
	// modelManager as the last block, followed by a closing comment.
	last := strings.Replace(managerConfig, "\n# next\nhooks: {}\n", "\n# end\n", 1)
	if out, err := replaceSettings([]byte(last), s); err != nil || !strings.HasSuffix(string(out), "\n\n# end\n") {
		t.Fatalf("closing comment lost: %v\n%s", err, out)
	}
	if _, err := replaceSettings([]byte("models: {}\n"), s); err == nil {
		t.Fatal("missing block accepted")
	}
}

func TestModelManager_DetectedLimits(t *testing.T) {
	m := New("", "", nil)
	mm := config.ModelManagerConfig{RAMGiB: 8}
	if v, r, vs, rs := m.limits(mm); v != 0 || r != 8 || vs != "detected" || rs != "config" {
		t.Fatalf("no hardware: %v %v %s %s", v, r, vs, rs)
	}
	size, small, name := uint64(24*gib), uint64(2*gib), "Tesla P40"
	m.SetHardware(&hw.HardwareSnapshot{Memory: hw.SystemMemory{CapacityBytes: uint64(10 * gib)}, Accelerators: []hw.Accelerator{
		{Model: &name, Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &size}},
		{Memory: hw.AcceleratorMemory{Kind: "dedicated", CapacityBytes: &small}},
		{Memory: hw.AcceleratorMemory{Kind: "shared_system", CapacityBytes: &size}}}})
	m.memTotal = 0 // no OS limit: keep the check independent of the test host
	if d := m.detected(); d.VRAMGiB != 24 || d.RAMGiB != 10 || d.GPU != name {
		t.Fatalf("detected %+v", d)
	}
	// An LXC limit shows only in the OS memory total: the smaller one wins.
	m.memTotal = uint64(8 * gib)
	if d := m.detected(); d.RAMGiB != 8 {
		t.Fatalf("container limit ignored: %+v", d)
	}
}

func TestModelManager_SettingsSaveReloads(t *testing.T) {
	a, b, cfgDir := t.TempDir(), t.TempDir(), t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	yamlCfg := fmt.Sprintf(`macros:
  "srv": llama-server
models:
  "m1":
    cmd: %s
modelManager:
  enabled: true
  apiKeys: [secret]
  auditLog: %s
  dirs:
    - {id: a, path: %s}
  templates:
    t:
      cmd: '${srv} --lazy-mode off'
      group: g
groups:
  "g":
    members:
      - "m1"
`, cmdYAML(filepath.Join(a, "x.gguf")), filepath.Join(cfgDir, "audit.jsonl"), a)
	_ = os.WriteFile(cfgPath, []byte(yamlCfg), 0o644)
	rt := &fakeRuntime{}
	var m *Manager
	m = New(cfgPath, "", func() {
		c, err := config.LoadConfig(cfgPath)
		if err != nil {
			t.Errorf("load: %v", err)
			return
		}
		m.Attach(c, rt)
	})
	m.reload()
	m.SetStartup(Startup{Config: cfgPath, Listen: ":8099", WatchConfig: true})

	var got struct {
		ConfigSHA string   `json:"configSha"`
		Settings  settings `json:"settings"`
		Startup   Startup  `json:"startup"`
	}
	w := call(m, "GET", "/api/manager/settings", "secret", nil, nil)
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.ConfigSHA == "" {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	if got.Startup.Listen != ":8099" || !got.Startup.WatchConfig {
		t.Fatalf("startup %+v", got.Startup)
	}
	// Template commands come back as written, with macros unexpanded.
	if cmd := got.Settings.Templates["t"].Cmd; cmd != "${srv} --lazy-mode off" {
		t.Fatalf("template cmd %q", cmd)
	}
	original := got.Settings.Templates["t"]
	changed := original
	changed.Cmd = "untrusted"
	got.Settings.Templates["t"] = changed
	if w := call(m, "POST", "/api/manager/settings", "secret", got, nil); w.Code != 403 {
		t.Fatalf("command edit accepted: %d", w.Code)
	}
	got.Settings.Templates["t"] = original
	unsafe := got
	unsafe.Settings.AllowedFlags = []string{"--other"}
	if w := call(m, "POST", "/api/manager/settings", "secret", unsafe, nil); w.Code != 403 {
		t.Fatalf("flag edit accepted: %d", w.Code)
	}
	// Dropping the dir that holds m1 is refused up front.
	s := got.Settings
	s.Dirs = []config.ModelManagerDir{{ID: "b", Path: b}}
	if w := call(m, "POST", "/api/manager/settings", "secret", map[string]any{"configSha": got.ConfigSHA, "settings": s}, nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "m1") {
		t.Fatalf("remove used dir: %d %s", w.Code, w.Body)
	}
	s.Dirs = append(got.Settings.Dirs, config.ModelManagerDir{ID: "b", Label: "B", Path: b})
	if w := call(m, "POST", "/api/manager/settings", "secret", map[string]any{"configSha": "stale", "settings": s}, nil); w.Code != http.StatusConflict {
		t.Fatalf("stale sha: %d", w.Code)
	}
	w = call(m, "POST", "/api/manager/settings", "secret", map[string]any{"configSha": got.ConfigSHA, "settings": s}, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var task Task
	_ = json.Unmarshal(w.Body.Bytes(), &task)
	for i := 0; i < 100 && task.State != TaskDone && task.State != TaskFailed; i++ {
		time.Sleep(50 * time.Millisecond)
		for _, x := range m.queue.list() {
			if x.ID == task.ID {
				task = x
			}
		}
	}
	cur, _ := m.state()
	if err := m.queue.flushPersist(); err != nil {
		t.Fatal(err)
	}
	if task.State != TaskDone || len(cur.ModelManager.Dirs) != 2 || cur.ModelManager.APIKeys[0] != "secret" {
		t.Fatalf("task %s %s dirs %v", task.State, task.Error, cur.ModelManager.Dirs)
	}
	if raw, _ := os.ReadFile(cfgPath); !strings.Contains(string(raw), "cmd: '${srv} --lazy-mode off'") {
		t.Fatalf("macro lost on save:\n%s", raw)
	}
}

const routingConfig = `# top
models:
  # big one
  "a":
    cmd: llama-server --port ${PORT} -m /m/a.gguf
    ttl: 600

  "b":
    cmd: llama-server --port ${PORT} -m /m/b.gguf
    capacities: {vram: 1}
    evict_cost: 3
    ttl: 60

groups:
  # one at a time
  "g":
    swap: true
    exclusive: true
    members:
      - "a"
      - "b"

macros:
  x: y
`

func TestModelManager_SetRoutingMovesGroupsAndKeepsRest(t *testing.T) {
	req := routingRequest{Use: "capacity", Pools: map[string]int64{"vram": 24576, "ram": 10240},
		Models: map[string]map[string]int64{"a": {"vram": 20000, "ram": 900, "evictCost": 10}, "b": {"vram": 500, "ram": 0, "evictCost": 0}}}
	out, err := setRouting([]byte(routingConfig), req)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, kept := range []string{"# top\nmodels:\n  # big one\n", "    ttl: 600\n    capacities: {vram: 20000, ram: 900}\n    evict_cost: 10\n\n  \"b\":", "    ttl: 60\n    capacities: {ram: 0, vram: 500}\n    evict_cost: 0\n", "macros:\n  x: y\n", "# one at a time"} {
		if !strings.Contains(s, kept) {
			t.Fatalf("%q missing:\n%s", kept, s)
		}
	}
	if strings.Contains(s, "evict_cost: 3") || strings.Contains(s, "\ngroups:") {
		t.Fatalf("old keys left:\n%s", s)
	}
	c, err := config.LoadConfigFromReader(strings.NewReader(s))
	if err != nil {
		t.Fatalf("%v\n%s", err, s)
	}
	r := c.Routing.Router
	if r.Use != "capacity" || r.Settings.Capacity.Pools["vram"] != 24576 || !slices.Equal(fileGroups(out), []string{"g"}) {
		t.Fatalf("routing %+v\n%s", r, s)
	}
	if c.Models["a"].Capacities["vram"] != 20000 || c.Models["a"].EvictCost != 10 || c.Models["b"].UnloadAfter != 60 {
		t.Fatalf("models %+v", c.Models)
	}
	// Switching back keeps capacities and groups; runs again on its own output.
	back, err := setRouting(out, routingRequest{Use: "group"})
	if err != nil {
		t.Fatal(err)
	}
	if c, err = config.LoadConfigFromReader(bytes.NewReader(back)); err != nil || c.Routing.Router.Use != "group" || c.Models["a"].Capacities["vram"] != 20000 || len(c.Routing.Router.Settings.Groups["g"].Members) != 2 {
		t.Fatalf("%v\n%s", err, back)
	}
	if _, err := setRouting([]byte(routingConfig), routingRequest{Use: "capacity", Models: map[string]map[string]int64{"zz": {}}}); err == nil {
		t.Fatal("unknown model accepted")
	}
}

func TestModelManager_RoutingEditPreservesSerialLoads(t *testing.T) {
	raw := []byte("models:\n  a:\n    cmd: 'echo a ${PORT}'\n    proxy: http://localhost:${PORT}\n    ttl: 30\nrouting:\n  scheduler:\n    use: fifo\n    settings:\n      fifo:\n        serialLoads: true\n")
	out, err := setRouting(raw, routingRequest{TTLs: map[string]int{"a": 60}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "serialLoads: true") {
		t.Fatalf("Model Manager routing edit dropped serialLoads:\n%s", out)
	}
	cfg, err := config.LoadConfigFromReader(strings.NewReader(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Routing.Scheduler.Settings.Fifo.SerialLoads {
		t.Fatal("serialLoads did not survive reloading edited config")
	}
}

func TestModelManager_SetRoutingFileWithoutFinalNewline(t *testing.T) {
	raw := "models:\n  \"a\":\n    cmd: llama-server --port ${PORT} -m /m/a.gguf"
	out, err := setRouting([]byte(raw), routingRequest{TTLs: map[string]int{"a": 30}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err := config.LoadConfigFromReader(bytes.NewReader(out)); err != nil || c.Models["a"].UnloadAfter != 30 {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestModelManager_LaunchArgs(t *testing.T) {
	model, proj, ctx, kv := launchArgs("/bin/llama-server --port 9 --model /m/a.gguf -mm /m/p.gguf -c 8192 -ctk q8_0 -ctv q8_0")
	if model != "/m/a.gguf" || proj != "/m/p.gguf" || ctx != 8192 || kv != "q8_0" {
		t.Fatal(model, proj, ctx, kv)
	}
	if model, _, _, _ := launchArgs("/bin/sd-server -m /m/img.gguf"); model != "" {
		t.Fatal("sd.cpp read as llama-server")
	}
}

func TestModelManager_EstimateHybridAndSlidingWindow(t *testing.T) {
	tensors := []ggufTensor{{Name: "blk.0.attn_q.weight", Size: 1000}}
	const mib = 1 << 20
	// qwen35-style: attention every 4th trunk layer, the nextn layer dense.
	q := &ggufHeader{Arch: "q", Tensors: tensors, Meta: map[string]any{
		"q.block_count": uint64(5), "q.nextn_predict_layers": uint64(1), "q.full_attention_interval": uint64(4),
		"q.attention.head_count": uint64(16), "q.attention.head_count_kv": uint64(2),
		"q.attention.key_length": uint64(256), "q.attention.value_length": uint64(256), "q.embedding_length": uint64(2048),
		"q.ssm.conv_kernel": uint64(4), "q.ssm.inner_size": uint64(4096), "q.ssm.state_size": uint64(128), "q.ssm.group_count": uint64(16),
	}}
	e, err := estimate([]*ggufHeader{q}, 0, 1000, "f16", 24, 10, "llama-server -ngl 99 -np 2")
	if err != nil {
		t.Fatal(err)
	}
	state := float64((3*(4096+2*16*128) + 128*4096) * 4 * 2) // one recurrent layer, two sequences
	wantKV := 2*2*512*2*1000.0 + 3*state
	if e.AttnLayers != 2 || e.KVBytesToken != 2*2*512*2 || math.Abs(e.KVGiB*gib-wantKV) > 1 {
		t.Fatalf("attn %d bytes/token %d kv %.0f want %.0f", e.AttnLayers, e.KVBytesToken, e.KVGiB*gib, wantKV)
	}

	// gemma4-style: per-layer sliding-window pattern, smaller SWA heads.
	g := &ggufHeader{Arch: "g", Tensors: tensors, Meta: map[string]any{
		"g.block_count": uint64(4), "g.attention.sliding_window": uint64(1024),
		"g.attention.sliding_window_pattern": []int64{1, 1, 1, 0}, "g.attention.head_count_kv": []int64{8, 8, 8, 2},
		"g.attention.head_count": uint64(16), "g.embedding_length": uint64(2816),
		"g.attention.key_length": uint64(512), "g.attention.value_length": uint64(512),
		"g.attention.key_length_swa": uint64(256), "g.attention.value_length_swa": uint64(256),
	}}
	cmd := "llama-server -ngl 99 -np 1 -ub 1024"
	if e, err = estimate([]*ggufHeader{g}, 0, 131072, "f16", 24, 10, cmd); err != nil {
		t.Fatal(err)
	}
	// SWA layers hold n_swa + ubatch = 2048 tokens; the dense layer the whole context.
	wantKV = 3*8*512*2*2048.0 + 2*1024*2*131072.0
	if math.Abs(e.KVGiB*gib-wantKV) > 1 || e.KVBytesToken != 2*1024*2 {
		t.Fatalf("kv %.0f MiB want %.0f MiB", e.KVGiB*gib/mib, wantKV/mib)
	}
	if e, _ = estimate([]*ggufHeader{g}, 0, 131072, "f16", 24, 10, cmd+" --swa-full"); math.Abs(e.KVGiB*gib-(3*8*512*2+2*1024*2)*131072.0) > 1 {
		t.Fatalf("--swa-full kv %.0f MiB", e.KVGiB*gib/mib)
	}
}

func TestModelManager_GGUFKeepsLayerArrays(t *testing.T) {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, uint32(7)) // bool elements
	binary.Write(&b, binary.LittleEndian, uint64(3))
	b.Write([]byte{1, 0, 1})
	v, err := readGGUFValue(&b, 9, "gemma4.attention.sliding_window_pattern")
	if err != nil || !reflect.DeepEqual(v, []int64{1, 0, 1}) {
		t.Fatalf("%v %v", v, err)
	}
}

func TestModelManager_SetRoutingEditsGroups(t *testing.T) {
	groups := map[string]groupSpec{
		"g":     {Swap: true, Exclusive: true, Members: []string{"a"}},
		"small": {Swap: false, Exclusive: false, Members: []string{"b"}},
	}
	out, err := setRouting([]byte(routingConfig), routingRequest{Use: "group", Groups: groups})
	if err != nil {
		t.Fatal(err)
	}
	if !groupsMatch(fileGroupSpecs(out), groups) || !strings.Contains(string(out), "# one at a time\n") {
		t.Fatalf("%v\n%s", fileGroupSpecs(out), out)
	}
	c, err := config.LoadConfigFromReader(bytes.NewReader(out))
	if err != nil || c.Routing.Router.Settings.Groups["small"].Swap || c.Routing.Router.Settings.Groups["small"].Members[0] != "b" {
		t.Fatalf("%v\n%s", err, out)
	}
	// Dropping a group and leaving a model out of every group.
	if out, err = setRouting(out, routingRequest{Use: "group", Groups: map[string]groupSpec{"g": {Swap: true, Exclusive: true, Members: []string{"a"}}}}); err != nil || strings.Contains(string(out), "small") {
		t.Fatalf("%v\n%s", err, out)
	}

	cfg, err := config.LoadConfigFromReader(strings.NewReader(routingConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelManager.Templates = map[string]config.ModelManagerTemplate{"t": {Group: "g"}}
	for _, bad := range []map[string]groupSpec{
		{"g": {Members: []string{"a"}}, "x": {Members: []string{"a"}}},
		{"g": {Members: []string{"zz"}}},
		{"g y": {}},
		{"other": {Members: []string{"a"}}},
	} {
		if groupsError(bad, cfg) == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if err := groupsError(groups, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestModelManager_OneTaskPerFile(t *testing.T) {
	release := make(chan struct{})
	done := make(chan struct{})
	q := newTaskQueue(func(Task) { done <- struct{}{} })
	run := func(ctx context.Context, t *Task) (any, error) { <-release; return nil, nil }
	first, err := q.addFor("/m/a.gguf", "move", "a", "x", run)
	if err != nil {
		t.Fatal("first task refused")
	}
	if busy, err := q.addFor("/m/a.gguf", "delete", "a", "x", run); !errors.Is(err, errBusy) || busy.ID != first.ID {
		t.Fatalf("second task on the same file accepted: %v %+v", err, busy)
	}
	if _, err := q.addFor("/m/b.gguf", "move", "b", "x", run); err != nil {
		t.Fatal("another file refused")
	}
	close(release)
	<-done
	<-done
	if _, err := q.addFor("/m/a.gguf", "move", "a", "x", func(ctx context.Context, t *Task) (any, error) { return nil, nil }); err != nil {
		t.Fatal("file still busy after its task ended")
	}
	<-done
}

func TestModelManager_SetRoutingTTLAndPartialSaves(t *testing.T) {
	// TTL only: router, groups and other keys untouched.
	out, err := setRouting([]byte(routingConfig), routingRequest{TTLs: map[string]int{"a": 1800, "b": -1}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "    ttl: 1800\n") || strings.Contains(s, "ttl: 600") || strings.Contains(s, "ttl: 60\n") || !strings.Contains(s, "evict_cost: 3") {
		t.Fatalf("ttl edit:\n%s", s)
	}
	c, err := config.LoadConfigFromReader(bytes.NewReader(out))
	if err != nil || c.Routing.Router.Use != "group" || c.Models["a"].UnloadAfter != 1800 || c.Models["b"].UnloadAfter != c.GlobalTTL {
		t.Fatalf("%v\n%s", err, s)
	}
	// VRAM-only capacities keep evict_cost as written.
	out, err = setRouting([]byte(routingConfig), routingRequest{Use: "capacity", Pools: map[string]int64{"vram": 24576},
		Models: map[string]map[string]int64{"a": {"vram": 20000}, "b": {"vram": 900}}})
	if err != nil {
		t.Fatal(err)
	}
	if c, err = config.LoadConfigFromReader(bytes.NewReader(out)); err != nil || c.Models["b"].EvictCost != 3 || c.Models["a"].Capacities["vram"] != 20000 || len(c.Models["a"].Capacities) != 1 {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestModelManager_TTLOnlyKeepsLegacyGroups(t *testing.T) {
	out, err := setRouting([]byte(routingConfig), routingRequest{TTLs: map[string]int{"a": 30}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\ngroups:\n  # one at a time\n") || strings.Contains(string(out), "routing:") {
		t.Fatalf("groups moved on a ttl-only save:\n%s", out)
	}
}

func TestModelManager_SetRoutingRejectsEvictCostPoolCollision(t *testing.T) {
	raw := []byte("models:\n  q:\n    cmd: llama-server ${PORT}\n    capacities: {vram: 100}\n    evict_cost: 4\nrouting:\n  router:\n    use: capacity\n    settings:\n      capacity:\n        pools: {vram: 24000}\n")
	_, err := setRouting(raw, routingRequest{
		Pools:  map[string]int64{"evictCost": 24000},
		Models: map[string]map[string]int64{"q": {"evictCost": 12000}},
	})
	if err == nil || !strings.Contains(err.Error(), "evictCost") {
		t.Fatalf("pool collision error=%v", err)
	}
}
