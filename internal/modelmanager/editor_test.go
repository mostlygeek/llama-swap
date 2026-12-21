package modelmanager

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

func TestEditor(t *testing.T) {
	m, path, _, rt := newTestManager(t, true, []string{"secret"})
	raw := strings.Replace(sampleConfig, "ttl: 900", "ttl: 900\n    aliases: [chat-off]\n    filters:\n      setParamsByID:\n        chat-off:\n          chat_template_kwargs:\n            enable_thinking: false\n    env: [TOKEN=private-value]\n    capabilities: {context: 4096, tools: true}", 1)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	const endpoint = "/api/manager/edit"
	if call(m, "GET", endpoint+"?id=a", "", nil, nil).Code == 200 {
		t.Fatal("missing authentication")
	}
	get := call(m, "GET", endpoint+"?id=a", "secret", nil, nil)
	if get.Code != 200 || strings.Contains(get.Body.String(), "private-value") || strings.Contains(get.Body.String(), "server-p40") {
		t.Fatal(get.Body.String())
	}
	req := editRequest{ID: "a", Base: sha([]byte(raw))}
	for k, v := range map[string]string{"aliases": "b", "name": "${env.TOKEN}", "cmd": "echo", "context": "-4", "cacheK": "abc", "threads": "1;id", "group": "x", "projector": "/etc/passwd", "ttl": "-2", "layers": "10000"} {
		req.Changes = map[string]string{k: v}
		if w := call(m, "POST", endpoint+"/preview", "secret", req, nil); w.Code != 400 {
			t.Fatalf("%s: %d %s", k, w.Code, w.Body.String())
		}
	}
	req.Changes = map[string]string{"context": "8192", "threads": "8", "aliases": "chat", "reasoningOffAliases": "chat", "group": "other", "ttl": "42", "layers": "22", "reasoning": "off", "cacheK": "q8_0", "name": "Example"}
	w := call(m, "POST", endpoint+"/preview", "secret", req, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), "private-value") {
		t.Fatal(w.Body.String())
	}
	if call(m, "POST", endpoint+"/apply", "secret", req, nil).Code != 409 {
		t.Fatal("missing preview accepted")
	}
	if err := json.Unmarshal(w.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if call(m, "POST", endpoint+"/apply", "secret", req, nil).Code != 409 {
		t.Fatal("stale preview accepted")
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	m.reload = func() {
		cfg, err := config.LoadConfig(path)
		if err == nil {
			m.Attach(cfg, rt)
		}
	}
	w = call(m, "POST", endpoint+"/apply", "secret", req, nil)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	for i := 0; i < 1000; i++ {
		task := m.queue.list()[0]
		if task.State == TaskFailed {
			t.Fatal(task.Error)
		}
		if task.State == TaskDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m.queue.list()[0].State != TaskDone {
		t.Fatal("reload timeout")
	}
	cfg, _ := m.state()
	a := cfg.Models["a"]
	if a.Name != "Example" || a.UnloadAfter != 42 || a.Capabilities.Context != 8192 || !a.Capabilities.Tools || !strings.Contains(a.Cmd, "-ngl 22") || a.Env[0] != "TOKEN=private-value" || !slices.Contains(a.Aliases, "chat") {
		t.Fatalf("bad edit %+v", a)
	}
	params, _, _ := a.Filters.SanitizedSetParamsByID("chat")
	if kwargs, ok := params["chat_template_kwargs"].(map[string]any); !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("reasoning-off alias params = %#v", params)
	}
	backups, _ := filepath.Glob(path + ".bak-manager-*")
	if len(backups) != 1 {
		t.Fatal(backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != raw {
		t.Fatal("bad backup")
	}
}

func TestEditorPreservesSharedAliasesWhenRenamingDisplayName(t *testing.T) {
	m, path, _, rt := newTestManager(t, true, []string{"secret"})
	raw := strings.Replace(sampleConfig, "ttl: 900", "ttl: 900\n    aliases: [legacy-a, legacy-b]", 1)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	req := editRequest{ID: "a", Base: sha([]byte(raw)), Changes: map[string]string{"name": "Renamed model", "ttl": "901"}}
	preview := call(m, "POST", "/api/manager/edit/preview", "secret", req, nil)
	if preview.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", preview.Code, preview.Body)
	}
	if err := json.Unmarshal(preview.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	m.reload = func() {
		cfg, err := config.LoadConfig(path)
		if err == nil {
			cfg.ModelManager = m.cfgForTest().ModelManager
			m.Attach(cfg, rt)
		}
	}
	applied := call(m, "POST", "/api/manager/edit/apply", "secret", req, nil)
	if applied.Code != http.StatusAccepted {
		t.Fatalf("apply = %d %s", applied.Code, applied.Body)
	}
	for i := 0; i < 500; i++ {
		tasks := m.queue.list()
		if len(tasks) > 0 && tasks[0].State == TaskDone {
			break
		}
		if len(tasks) > 0 && tasks[0].State == TaskFailed {
			t.Fatalf("edit task failed: %+v", tasks[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	cfg, _ := m.state()
	model := cfg.Models["a"]
	if model.Name != "Renamed model" || !slices.Equal(model.Aliases, []string{"legacy-a", "legacy-b"}) {
		t.Fatalf("renamed model lost its aliases: %+v", model)
	}
	for _, alias := range model.Aliases {
		if owner, ok := cfg.RealModelName(alias); !ok || owner != "a" {
			t.Fatalf("alias %s resolves to %q, found=%v", alias, owner, ok)
		}
	}
}

func TestEditBusy(t *testing.T) {
	m, path, _, rt := newTestManager(t, true, []string{"secret"})
	rt.inflight = 1
	req := editRequest{ID: "a", Base: sha([]byte(sampleConfig)), Changes: map[string]string{"ttl": "10"}}
	w := call(m, "POST", "/api/manager/edit/preview", "secret", req, nil)
	if err := json.Unmarshal(w.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	w = call(m, "POST", "/api/manager/edit/apply", "secret", req, nil)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	for i := 0; i < 100 && m.queue.list()[0].Message == ""; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !m.queue.cancel(m.queue.list()[0].ID) {
		t.Fatal("cannot cancel")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tasks := m.queue.list()
		if len(tasks) == 1 && (tasks[0].State == TaskCancelled || tasks[0].State == TaskFailed || tasks[0].State == TaskDone) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled edit worker did not finish before test cleanup: %+v", tasks)
		}
		time.Sleep(time.Millisecond)
	}
	// The task notification appends the final audit line after the state
	// changes; wait for it so TempDir cleanup does not race that write.
	cfg, _ := m.state()
	for !strings.Contains(readFileString(cfg.ModelManager.AuditLog), `"state":"cancelled"`) {
		if time.Now().After(deadline) {
			t.Fatal("cancelled edit was not audited")
		}
		time.Sleep(time.Millisecond)
	}
	if data, _ := os.ReadFile(path); string(data) != sampleConfig {
		t.Fatal("changed while busy")
	}
}

func readFileString(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

func TestEditorTemplateAndAmbiguousFlags(t *testing.T) {
	m, path, _, _ := newTestManager(t, true, []string{"secret"})
	cfg, _ := m.state()
	mm := cfg.ModelManager
	alt := mm.Templates["p40"]
	alt.Cmd = "${server-p40} --lazy-mode on"
	alt.MaxCtx = 16384
	mm.Templates["alternate"] = alt
	raw := strings.Replace(sampleConfig, "/m/a.gguf", "/m/a.gguf -c 8192 --threads 4", 1)
	raw = strings.Replace(raw, "--model /m/a.gguf", "--lazy-mode off --model /m/a.gguf", 1)
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded.ModelManager = mm
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	n := child(child(doc.Content[0], "models"), "a")
	templates := map[string]string{"p40": "${server-p40} --lazy-mode off", "alternate": alt.Cmd}
	groups := fileGroupSpecs([]byte(raw))
	form := newEditForm("a", []byte(raw), n, loaded, groups, templates, false)
	if form.Values["template"] != "p40" || form.Values["context"] != "8192" {
		t.Fatal(form)
	}
	for _, value := range []string{"32768", "16384"} {
		next, err := form.patch([]byte(raw), n, loaded, groups, templates, map[string]string{"template": "alternate", "context": value})
		if value == "32768" {
			if err == nil {
				t.Fatal("template limit bypassed")
			}
			continue
		}
		if err != nil || !strings.Contains(string(next), "${server-p40} --lazy-mode on --model /m/a.gguf -c 16384 --threads 4") {
			t.Fatalf("template change lost custom command: %v", err)
		}
	}
	for _, args := range [][]string{{"-c", "8192", "--ctx-size", "1024"}, {"--ctx-size=1024"}, {"-c"}} {
		if _, ok := editValue(args, editFlags["context"]); ok {
			t.Fatalf("accepted ambiguous command %v", args)
		}
	}
}
