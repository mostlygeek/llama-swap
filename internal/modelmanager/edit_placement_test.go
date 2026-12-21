package modelmanager

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

const (
	placementGPUA = "GPU-11111111-1111-1111-1111-111111111111"
	placementGPUB = "GPU-22222222-2222-2222-2222-222222222222"
	placementGPUC = "GPU-33333333-3333-3333-3333-333333333333"
)

func placementEditConfig(auditLog, modelsDir string) string {
	return fmt.Sprintf(`# placement config
healthCheckTimeout: 600

models:
  # first model
  "a":
    cmd: |
      ${server-p40} --model /m/a.gguf
    ttl: 900
    metadata:
      owner: "a"
    placement:
      singleMiB: 8000
      splitMiB:
        %s: 5000
        %s: 4000
      protected: false
  "b":
    cmd: ${server-p40} --model /m/b.gguf
    aliases: [bee]
    sendLoadingState: true
    metadata:
      owner: "b"
    placement:
      singleMiB: 6000

macros:
  "server-p40": >
    /bin/llama-server --port ${PORT}

modelManager:
  enabled: true
  apiKeys: [secret]
  auditLog: %s
  dirs:
    - {id: cold, path: %s}

routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: %s
              capacityMiB: 24000
              marginMiB: 1000
              externalMiB: 1000
            - uuid: %s
              capacityMiB: 12000
              marginMiB: 500
              externalMiB: 500
`, placementGPUA, placementGPUB, auditLog, modelsDir, placementGPUA, placementGPUB)
}

// newPlacementEditManager writes a capacity placement config that also
// carries its modelManager settings, so a reload keeps the manager usable.
func newPlacementEditManager(t *testing.T) (*Manager, string, string, *fakeRuntime) {
	t.Helper()
	cfgDir := t.TempDir()
	raw := placementEditConfig(filepath.Join(cfgDir, "audit.jsonl"), t.TempDir())
	path := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	var m *Manager
	m = New(path, "", func() {
		if c, err := config.LoadConfig(path); err == nil {
			m.Attach(c, rt)
		}
	})
	t.Cleanup(m.queue.closePersistence)
	m.Attach(cfg, rt)
	return m, path, raw, rt
}

func TestRoutingPlacementReadUsesValidatedCapacityAfterDriverFailure(t *testing.T) {
	binDir := t.TempDir()
	statePath := filepath.Join(binDir, "state")
	logPath := filepath.Join(binDir, "queries")
	if err := os.WriteFile(statePath, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
echo "$*" >> "$NVIDIA_FAKE_LOG"
case "$*" in
  *--query-compute-apps=*) printf 'No running processes found.\n' ;;
  *--query-gpu=*)
    if [ "$(cat "$NVIDIA_FAKE_STATE")" = fail ]; then
      echo 'driver unavailable' >&2
      exit 1
    fi
    printf 'GPU-11111111-1111-1111-1111-111111111111, 24576, 1000, 512\n'
    ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "nvidia-smi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("NVIDIA_FAKE_STATE", statePath)
	t.Setenv("NVIDIA_FAKE_LOG", logPath)

	dir := t.TempDir()
	modelsDir := filepath.Join(dir, "models")
	if err := os.Mkdir(modelsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`models:
  model:
    cmd: llama-server --model /m/model.gguf
    proxy: http://localhost:9999
    placement:
      singleMiB: 1024
modelManager:
  enabled: true
  apiKeys: [secret]
  dirs:
    - {id: cold, path: %q}
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: %s
`, modelsDir, placementGPUA)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Routing.Router.Settings.Capacity.Placement.GPUs[0].CapacityMiB; got != 24064 {
		t.Fatalf("initial automatic capacity = %d, want 24064", got)
	}
	m := New(path, "", func() {})
	t.Cleanup(m.queue.closePersistence)
	m.Attach(cfg, &fakeRuntime{})

	if err := os.WriteFile(statePath, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := call(m, http.MethodGet, "/api/manager/routing", "secret", nil, nil)
	if got.Code != http.StatusOK {
		t.Fatalf("routing GET failed after driver loss: %d %s", got.Code, got.Body)
	}
	if !strings.Contains(got.Body.String(), `"capacityMiB":24064`) {
		t.Fatalf("routing GET omitted cached automatic capacity: %s", got.Body)
	}
	after, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("read-only routing GET queried the unavailable driver: before=%q after=%q", before, after)
	}
}

func TestRoutingPlacementReadRejectsPoolWriteAndRequiresGroupConfirmation(t *testing.T) {
	m, path, raw, _ := newPlacementEditManager(t)
	get := call(m, http.MethodGet, "/api/manager/routing", "secret", nil, nil)
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `"placement"`) || !strings.Contains(get.Body.String(), placementGPUA) {
		t.Fatalf("placement state missing: %d %s", get.Code, get.Body)
	}
	poolWrite := routingRequest{ConfigSHA: sha([]byte(raw)), Use: "capacity", Pools: map[string]int64{"vram": 24576}, Models: map[string]map[string]int64{}}
	if w := call(m, http.MethodPost, "/api/manager/routing", "secret", poolWrite, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "placement") {
		t.Fatalf("pool write over placement: %d %s", w.Code, w.Body)
	}
	if got, _ := os.ReadFile(path); string(got) != raw {
		t.Fatal("rejected pool write changed config")
	}
	groupWrite := routingRequest{ConfigSHA: sha([]byte(raw)), Use: "group", Pools: map[string]int64{}}
	if w := call(m, http.MethodPost, "/api/manager/routing", "secret", groupWrite, nil); w.Code != http.StatusConflict {
		t.Fatalf("group switch did not require explicit confirmation: %d %s", w.Code, w.Body)
	}
	if got, _ := os.ReadFile(path); string(got) != raw {
		t.Fatal("unconfirmed group switch changed config")
	}
	groupWrite.ConfirmPlacementExit = true
	w := call(m, http.MethodPost, "/api/manager/routing", "secret", groupWrite, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("confirmed group switch: %d %s", w.Code, w.Body)
	}
	var submitted Task
	if err := json.Unmarshal(w.Body.Bytes(), &submitted); err != nil || submitted.ID == "" {
		t.Fatalf("confirmed switch returned no task ID: task=%+v err=%v", submitted, err)
	}
	var completed *Task
	for i := 0; i < 200; i++ {
		for _, task := range m.queue.list() {
			if task.ID == submitted.ID && task.State != TaskQueued && task.State != TaskRunning {
				completed = &task
				break
			}
		}
		if completed != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if completed == nil || completed.State != TaskDone {
		t.Fatalf("confirmed switch task did not complete successfully: task=%+v", completed)
	}
	current, err := config.LoadConfig(path)
	if err != nil || current.Routing.Router.Use != "group" || current.Routing.Router.Settings.Capacity.Placement == nil {
		after, _ := os.ReadFile(path)
		t.Fatalf("confirmed switch lost the retained placement config: cfg=%+v err=%v tasks=%+v raw=%s", current.Routing.Router, err, m.queue.list(), after)
	}
}

func editFormOf(t *testing.T, m *Manager, id string) editForm {
	t.Helper()
	w := call(m, "GET", "/api/manager/edit?id="+id, "secret", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("form %s: %d %s", id, w.Code, w.Body)
	}
	var f editForm
	if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// previewEdit posts changes and returns the recorder plus the decoded review.
func previewEdit(t *testing.T, m *Manager, req editRequest) (*httptest.ResponseRecorder, editRequest) {
	t.Helper()
	w := call(m, "POST", "/api/manager/edit/preview", "secret", req, nil)
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
	}
	return w, req
}

func waitEditTask(t *testing.T, m *Manager, w *httptest.ResponseRecorder) {
	t.Helper()
	var task Task
	if err := json.Unmarshal(w.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		for _, x := range m.queue.list() {
			if x.ID == task.ID {
				task = x
			}
		}
		if task.State == TaskDone || task.State == TaskFailed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if task.State != TaskDone {
		t.Fatalf("edit task %s: %s", task.State, task.Error)
	}
	if err := m.queue.flushPersist(); err != nil {
		t.Fatal(err)
	}
}

func TestEditPlacement_PreviewApplyReopen(t *testing.T) {
	m, path, raw, _ := newPlacementEditManager(t)
	form := editFormOf(t, m, "a")
	for k, want := range map[string]string{
		"ttl":                                 "900",
		"placement.singleMiB":                 "8000",
		"placement.maxReplicas":               "0",
		"placement.protected":                 "false",
		"placement.policy.mode":               "auto",
		"placement.policy.gpus":               "",
		"placement.splitMiB." + placementGPUA: "5000",
		"placement.splitMiB." + placementGPUB: "4000",
	} {
		if form.Values[k] != want {
			t.Errorf("%s = %q, want %q", k, form.Values[k], want)
		}
	}
	if _, ok := form.Values["placement.splitMiB."+placementGPUC]; ok {
		t.Fatal("split field offered for an unconfigured GPU")
	}
	if !slices.Equal(form.Choices["placement.maxReplicas"], []string{"0", "1", "2"}) ||
		!slices.Equal(form.Choices["placement.protected"], []string{"false", "true"}) {
		t.Fatalf("choices %v", form.Choices)
	}

	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{
		"ttl":                                 "120",
		"placement.singleMiB":                 "9000",
		"placement.maxReplicas":               "1",
		"placement.protected":                 "true",
		"placement.splitMiB." + placementGPUA: "6000",
		"placement.splitMiB." + placementGPUB: "3000",
		"placement.policy.mode":               "prefer",
		"placement.policy.gpus":               placementGPUB,
	}}
	w, req := previewEdit(t, m, req)
	if w.Code != http.StatusOK || req.Preview == "" {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	w = call(m, "POST", "/api/manager/edit/apply", "secret", req, nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}
	waitEditTask(t, m, w)

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Models["a"]
	if a.Placement == nil || a.Placement.SingleMiB != 9000 || a.Placement.MaxReplicas != 1 ||
		!a.Placement.Protected || !reflect.DeepEqual(a.Placement.SplitMiB, map[string]int64{placementGPUA: 6000, placementGPUB: 3000}) {
		t.Fatalf("saved placement %+v", a.Placement)
	}
	if a.Placement.Policy == nil || a.Placement.Policy.Mode != "prefer" || !slices.Equal(a.Placement.Policy.GPUs, []string{placementGPUB}) {
		t.Fatalf("saved manual policy %+v", a.Placement.Policy)
	}
	if a.UnloadAfter != 120 {
		t.Fatalf("ttl %d", a.UnloadAfter)
	}
	b := cfg.Models["b"]
	if b.Placement == nil || b.Placement.SingleMiB != 6000 || b.SendLoadingState == nil || !*b.SendLoadingState ||
		!slices.Equal(b.Aliases, []string{"bee"}) || b.Metadata["owner"] != "b" {
		t.Fatalf("unrelated model changed: %+v", b)
	}
	saved, _ := os.ReadFile(path)
	for _, kept := range []string{"# first model", `owner: "a"`, `owner: "b"`, "aliases: [bee]", "sendLoadingState: true", "singleMiB: 6000", placementGPUB + ": 3000"} {
		if !strings.Contains(string(saved), kept) {
			t.Fatalf("%q lost:\n%s", kept, saved)
		}
	}

	form = editFormOf(t, m, "a")
	for k, want := range map[string]string{
		"ttl":                                 "120",
		"placement.singleMiB":                 "9000",
		"placement.maxReplicas":               "1",
		"placement.protected":                 "true",
		"placement.splitMiB." + placementGPUA: "6000",
		"placement.splitMiB." + placementGPUB: "3000",
	} {
		if form.Values[k] != want {
			t.Errorf("reopened %s = %q, want %q", k, form.Values[k], want)
		}
	}

	// 0 means no participation: with every GPU at 0 the plan is dropped and
	// the single-GPU plan is kept.
	req = editRequest{ID: "a", Base: sha(saved), Changes: map[string]string{
		"placement.splitMiB." + placementGPUA: "0",
		"placement.splitMiB." + placementGPUB: "0",
	}}
	if w, req = previewEdit(t, m, req); w.Code != http.StatusOK {
		t.Fatalf("preview removal: %d %s", w.Code, w.Body)
	}
	if w := call(m, "POST", "/api/manager/edit/apply", "secret", req, nil); w.Code != http.StatusAccepted {
		t.Fatalf("apply removal: %d %s", w.Code, w.Body)
	} else {
		waitEditTask(t, m, w)
	}
	cfg, err = config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Models["a"]; a.Placement == nil || len(a.Placement.SplitMiB) != 0 || a.Placement.SingleMiB != 9000 {
		t.Fatalf("split not removed: %+v", a.Placement)
	}
	if saved, _ = os.ReadFile(path); strings.Contains(string(saved), "splitMiB") {
		t.Fatalf("splitMiB kept:\n%s", saved)
	}
}

func TestEditPlacement_KeepsUneditedKeys(t *testing.T) {
	m, path, raw, _ := newPlacementEditManager(t)
	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{"placement.maxReplicas": "1"}}
	w, req := previewEdit(t, m, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if w = call(m, "POST", "/api/manager/edit/apply", "secret", req, nil); w.Code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", w.Code, w.Body)
	}
	waitEditTask(t, m, w)
	saved, _ := os.ReadFile(path)
	for _, kept := range []string{"singleMiB: 8000", placementGPUA + ": 5000", placementGPUB + ": 4000", "protected: false", "ttl: 900"} {
		if !strings.Contains(string(saved), kept) {
			t.Fatalf("%q lost:\n%s", kept, saved)
		}
	}
}

func TestEditPlacement_LoweringReplicaLimitClearsReplicaPolicy(t *testing.T) {
	_, _, raw, _ := newPlacementEditManager(t)
	raw = strings.Replace(raw, "      singleMiB: 8000\n", "      maxReplicas: 2\n      replicaTTLSeconds: 300\n      replicaMinSavingsSeconds: 5\n      replicaQueueThreshold: 4\n      singleMiB: 8000\n", 1)
	cfg, err := config.LoadConfigFromReader(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	out, err := editPlacement([]byte(raw), "a", cfg, map[string]string{"placement.maxReplicas": "1"})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := config.LoadConfigFromReader(strings.NewReader(string(out)))
	if err != nil {
		t.Fatalf("lowered replica limit left invalid policy fields: %v\n%s", err, out)
	}
	p := updated.Models["a"].Placement
	if p.MaxReplicas != 1 || p.ReplicaTTLSeconds != 0 || p.ReplicaMinSavingsSeconds != 0 || p.ReplicaQueueThreshold != 0 {
		t.Fatalf("replica policy was not cleared: %+v", p)
	}
}

func TestEditPlacement_RejectsInvalidChanges(t *testing.T) {
	m, path, raw, _ := newPlacementEditManager(t)
	base := sha([]byte(raw))
	for _, changes := range []map[string]string{
		{"placement.singleMiB": "1.5"},
		{"placement.singleMiB": "-1"},
		{"placement.singleMiB": "01"},
		{"placement.singleMiB": " 1"},
		{"placement.singleMiB": "9223372036854775808"},
		{"placement.maxReplicas": "3"},
		{"placement.maxReplicas": "01"},
		{"placement.protected": "True"},
		{"placement.protected": "1"},
		{"placement.splitMiB." + placementGPUA: "-4"},
		{"placement.splitMiB." + placementGPUA: "1.0"},
		{"placement.splitMiB." + placementGPUA: "22001"},
		{"placement.splitMiB." + placementGPUC: "100"},
		{"placement.bogus": "1"},
		{"placement.singleMiB": "15000", "placement.maxReplicas": "2"},
		{"placement.singleMiB": "0", "placement.splitMiB." + placementGPUB: "0"},
	} {
		req := editRequest{ID: "a", Base: base, Changes: changes}
		if w := call(m, "POST", "/api/manager/edit/preview", "secret", req, nil); w.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", changes, w.Code, w.Body)
		}
	}
	// The request body itself must be strict JSON with no unknown fields.
	for _, body := range []string{
		fmt.Sprintf(`{"id":"a","base":%q,"changes":{"ttl":"1"},"extra":1}`, base),
		fmt.Sprintf(`{"id":"a","base":%q,"changes":{"ttl":"1"}} {}`, base),
	} {
		r := httptest.NewRequest("POST", "/api/manager/edit/preview", strings.NewReader(body))
		r.Header.Set("X-Manager-Key", "secret")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %s: %d", body, w.Code)
		}
	}
	if now, _ := os.ReadFile(path); string(now) != raw {
		t.Fatal("config changed on a rejected edit")
	}
}

func TestEditPlacement_StaleConfig(t *testing.T) {
	m, path, raw, _ := newPlacementEditManager(t)
	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{"placement.singleMiB": "9000"}}
	w, req := previewEdit(t, m, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	if err := os.WriteFile(path, []byte(raw+"# hand edit\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if w := call(m, "POST", "/api/manager/edit/apply", "secret", req, nil); w.Code != http.StatusConflict {
		t.Fatalf("changed file accepted: %d %s", w.Code, w.Body)
	}
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	other := req
	other.Changes = map[string]string{"placement.singleMiB": "7000"}
	if w := call(m, "POST", "/api/manager/edit/apply", "secret", other, nil); w.Code != http.StatusConflict {
		t.Fatalf("unreviewed change accepted: %d %s", w.Code, w.Body)
	}
	if w := call(m, "POST", "/api/manager/edit/apply", "secret", req, nil); w.Code != http.StatusAccepted {
		t.Fatalf("reviewed change refused: %d %s", w.Code, w.Body)
	} else {
		waitEditTask(t, m, w)
	}
}

func TestEditPlacement_InactiveModes(t *testing.T) {
	// Legacy group routing keeps the editor as it was.
	m, _, _, _ := newTestManager(t, true, []string{"secret"})
	form := editFormOf(t, m, "a")
	for k := range form.Values {
		if strings.HasPrefix(k, placementPrefix) {
			t.Fatalf("placement field %s offered outside placement mode", k)
		}
	}
	legacy := editRequest{ID: "a", Base: sha([]byte(sampleConfig)), Changes: map[string]string{"placement.singleMiB": "9000"}}
	if w := call(m, "POST", "/api/manager/edit/preview", "secret", legacy, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("placement change accepted in legacy mode: %d %s", w.Code, w.Body)
	}
	legacy.Changes = map[string]string{"ttl": "300"}
	if w := call(m, "POST", "/api/manager/edit/preview", "secret", legacy, nil); w.Code != http.StatusOK {
		t.Fatalf("ttl edit broken in legacy mode: %d %s", w.Code, w.Body)
	}

	// Capacity router with pools, not placement: placement stays out.
	raw := `models:
  "a":
    cmd: llama-server --port ${PORT} --model /m/a.gguf
    placement:
      singleMiB: 8000
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools: {vram: 24000}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelManager = config.ModelManagerConfig{Enabled: true, APIKeys: []string{"secret"},
		AuditLog: filepath.Join(dir, "audit.jsonl")}.WithDefaults()
	rt := &fakeRuntime{}
	var pools *Manager
	pools = New(path, "", func() {
		if c, err := config.LoadConfig(path); err == nil {
			c.ModelManager = cfg.ModelManager
			pools.Attach(c, rt)
		}
	})
	pools.Attach(cfg, rt)
	form = editFormOf(t, pools, "a")
	for k := range form.Values {
		if strings.HasPrefix(k, placementPrefix) {
			t.Fatalf("placement field %s offered with pools", k)
		}
	}
	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{"placement.singleMiB": "9000"}}
	if w := call(pools, "POST", "/api/manager/edit/preview", "secret", req, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("placement change accepted with pools: %d %s", w.Code, w.Body)
	}
}

func TestEditPlacement_UnsupportedMacroIsSafe(t *testing.T) {
	dir := t.TempDir()
	raw := fmt.Sprintf(`models:
  "a":
    cmd: llama-server --port ${PORT} --model /m/a.gguf
    placement:
      singleMiB: ${MIB}
  "b":
    cmd: llama-server --port ${PORT} --model /m/b.gguf
    placement:
      singleMiB: 6000
  "c":
    cmd: llama-server --port ${PORT} --model /m/c.gguf
    placement: &shared
      singleMiB: 7000
  "d":
    cmd: llama-server --port ${PORT} --model /m/d.gguf
    placement: {singleMiB: 7000}
macros:
  MIB: 8000
routing:
  router:
    use: capacity
    settings:
      capacity:
        placement:
          gpus:
            - uuid: %s
              capacityMiB: 24000
            - uuid: %s
              capacityMiB: 12000
`, placementGPUA, placementGPUB)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ModelManager = config.ModelManagerConfig{Enabled: true, APIKeys: []string{"secret"},
		AuditLog: filepath.Join(dir, "audit.jsonl")}.WithDefaults()
	rt := &fakeRuntime{}
	var m *Manager
	m = New(path, "", func() {
		if c, err := config.LoadConfig(path); err == nil {
			c.ModelManager = cfg.ModelManager
			m.Attach(c, rt)
		}
	})
	m.Attach(cfg, rt)

	form := editFormOf(t, m, "a")
	for k := range form.Values {
		if strings.HasPrefix(k, placementPrefix) {
			t.Fatalf("macro placement field %s offered", k)
		}
	}
	// An anchored or flow-style placement is not rewritten either.
	for _, id := range []string{"c", "d"} {
		for k := range editFormOf(t, m, id).Values {
			if strings.HasPrefix(k, placementPrefix) {
				t.Fatalf("%s placement field %s offered", id, k)
			}
		}
	}
	if form := editFormOf(t, m, "b"); form.Values["placement.singleMiB"] != "6000" {
		t.Fatalf("literal placement hidden next to a macro: %v", form.Values)
	}
	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{"placement.singleMiB": "9000"}}
	if w := call(m, "POST", "/api/manager/edit/preview", "secret", req, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("macro placement edited: %d %s", w.Code, w.Body)
	}
	if now, _ := os.ReadFile(path); string(now) != raw {
		t.Fatal("config changed")
	}
}
