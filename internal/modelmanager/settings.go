package modelmanager

// Editing the modelManager block of the config from the UI. Keys, enabled,
// auditLog and hfTokenFile are never returned nor changed here.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"gopkg.in/yaml.v3"
)

type settings struct {
	Dirs              []config.ModelManagerDir               `json:"dirs" yaml:"dirs"`
	VRAMGiB           float64                                `json:"vramGiB" yaml:"vramGiB"`
	RAMGiB            float64                                `json:"ramGiB" yaml:"ramGiB"`
	FreeMarginPercent float64                                `json:"freeMarginPercent" yaml:"freeMarginPercent"`
	DownloadLimitMBps float64                                `json:"downloadLimitMBps" yaml:"downloadLimitMBps"`
	AllowedFlags      []string                               `json:"allowedFlags" yaml:"allowedFlags"`
	Templates         map[string]config.ModelManagerTemplate `json:"templates" yaml:"templates"`
}

func settingsOf(mm config.ModelManagerConfig) settings {
	return settings{mm.Dirs, mm.VRAMGiB, mm.RAMGiB, mm.FreeMarginPercent, mm.DownloadLimitMBps, mm.AllowedFlags, mm.Templates}
}

func (m *Manager) handleSettingsGet(w http.ResponseWriter, cfg config.Config) {
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cfg, err = m.snapshot(raw)
	if err != nil {
		writeErr(w, 409, errors.New("cannot validate current settings"))
		return
	}
	groups := fileGroups(raw)
	// Show template commands as written, macros unexpanded, so saving them
	// back keeps following ${server-p40} and friends.
	st := settingsOf(cfg.ModelManager)
	st.Templates = make(map[string]config.ModelManagerTemplate, len(cfg.ModelManager.Templates))
	for name, t := range cfg.ModelManager.Templates {
		t.Cmd = rawTemplateCmd(raw, name, "")
		if t.Cmd != "" {
			st.Templates[name] = t
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configSha": sha(raw), "settings": st, "detected": m.detected(),
		"groups": groups, "mounts": hw.LocalStorage(), "startup": m.startupFlags(),
	})
}

func (m *Manager) readConfig() ([]byte, error) {
	if m.configPath == "" {
		return nil, errors.New("editing settings needs -config")
	}
	realPath, err := filepath.EvalSymlinks(m.configPath)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(realPath)
}

func (m *Manager) handleSettingsPost(w http.ResponseWriter, r *http.Request, actor string) {
	var req struct {
		ConfigSHA string   `json:"configSha"`
		Settings  settings `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	want := req.Settings
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if sha(raw) != req.ConfigSHA {
		writeErr(w, http.StatusConflict, errors.New("the config changed since it was loaded; reload"))
		return
	}
	// Compare with the file the form was loaded from, not the running config.
	cfg, err := m.snapshot(raw)
	if err != nil {
		writeErr(w, http.StatusConflict, errors.New("cannot validate current settings"))
		return
	}
	mm := cfg.ModelManager
	if !slices.Equal(mm.AllowedFlags, want.AllowedFlags) {
		writeErr(w, 403, errors.New("edit commands and allowed flags in the configuration file"))
		return
	}
	if want.FreeMarginPercent < 0 || want.FreeMarginPercent > 100 || want.RAMGiB < 0 || want.VRAMGiB < 0 || want.DownloadLimitMBps < 0 || want.DownloadLimitMBps > 10000 {
		writeErr(w, 400, errors.New("invalid storage or memory limits"))
		return
	}
	for name := range mm.Templates {
		if _, ok := want.Templates[name]; !ok && rawTemplateCmd(raw, name, "") != "" {
			writeErr(w, 403, errors.New("templates cannot be removed here"))
			return
		}
	}
	for name, t := range want.Templates {
		if old, exists := mm.Templates[name]; exists && t.DefaultCtx != old.DefaultCtx {
			writeErr(w, http.StatusForbidden, errors.New("template default context is automatic; edit maxCtx to change its limit"))
			return
		}
		if !groupNameRe.MatchString(t.Group) || t.DefaultCtx < 512 || t.MaxCtx < t.DefaultCtx || len(t.KVTypes) == 0 {
			writeErr(w, 400, errors.New("invalid template defaults"))
			return
		}
		_, exists := mm.Templates[name]
		if !exists || t.Cmd == "" || t.Cmd != rawTemplateCmd(raw, name, "") {
			writeErr(w, 403, errors.New("template commands are read-only"))
			return
		}
		for _, kv := range t.KVTypes {
			if _, ok := kvBytesPerElem[kv]; !ok {
				writeErr(w, 400, errors.New("invalid KV type"))
				return
			}
		}
	}
	for _, d := range want.Dirs {
		if strings.ContainsAny(d.Path, "$\r\n") || strings.Contains(d.Label, "${") || d.Kind != "" && d.Kind != "gguf" && d.Kind != "assets" {
			writeErr(w, 400, errors.New("invalid disk settings"))
			return
		}
	}
	// Disks from -config-dir files stay in their files: the primary keeps
	// only its own, and the loader appends the rest after them.
	write, expect, err := splitDirs(raw, mm.Dirs, want.Dirs)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	keys := cfg.ModelManager.APIKeys
	check := func(c config.Config) error {
		if !reflect.DeepEqual(c.ModelManager.APIKeys, keys) {
			return errors.New("manager keys would change")
		}
		got := settingsOf(c.ModelManager)
		// Validation fills defaults; compare what was asked for.
		if !slices.Equal(got.Dirs, expect) || !slices.Equal(got.AllowedFlags, mm.AllowedFlags) || got.DownloadLimitMBps != want.DownloadLimitMBps || !reflect.DeepEqual(templateNames(got), templateNames(settingsOf(mm))) {
			return errors.New("the saved settings differ from the request")
		}
		for name, t := range want.Templates {
			g := got.Templates[name]
			if g.Group != t.Group || g.TTL != t.TTL || g.DefaultCtx != t.DefaultCtx || g.MaxCtx != t.MaxCtx || !slices.Equal(g.KVTypes, t.KVTypes) {
				return fmt.Errorf("template %s: a -config-dir file also sets its defaults; edit them there", name)
			}
		}
		for _, d := range cfg.ModelManager.Dirs {
			if slices.ContainsFunc(want.Dirs, func(n config.ModelManagerDir) bool { return n.Path == d.Path }) {
				continue
			}
			for id, mc := range c.Models {
				if usesDirectory(mc, d.Path) {
					return fmt.Errorf("dir %s still holds model %s; move or delete it first", d.ID, id)
				}
			}
		}
		return nil
	}
	// Check now, so mistakes come back as 400 instead of a failed task.
	written := want
	written.Dirs = write
	if written.Templates, err = m.ownKVTypes(want.Templates); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	newRaw, err := replaceSettings(raw, written)
	if err == nil {
		var c config.Config
		if c, err = m.loadCandidate(m.configPath, newRaw); err == nil {
			err = check(c)
		}
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	t, err := m.queue.add("settings", "model manager settings", actor, func(ctx context.Context, t *Task) (any, error) {
		releaseConfig, err := m.waitIdle(ctx, t)
		if err != nil {
			return nil, err
		}
		defer releaseConfig()
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t,
			action: "settings",
			edit: func(cur []byte) ([]byte, error) {
				if !bytes.Equal(cur, raw) {
					return nil, errors.New("the config changed while waiting; nothing saved")
				}
				return newRaw, nil
			},
			check:  check,
			done:   func(c config.Config) bool { return slices.Equal(c.ModelManager.Dirs, expect) },
			detail: map[string]any{"templates": templateNames(want)},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"backup": backup}, nil
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, http.StatusAccepted, t)
}

// splitDirs returns the disks to write to the primary file and the merged
// list expected after loading. Disks defined in -config-dir files must come
// back unchanged.
func splitDirs(raw []byte, merged, want []config.ModelManagerDir) (write, expect []config.ModelManagerDir, err error) {
	var primary struct {
		ModelManager struct {
			Dirs []config.ModelManagerDir `yaml:"dirs"`
		} `yaml:"modelManager"`
	}
	if err := yaml.Unmarshal(raw, &primary); err != nil {
		return nil, nil, err
	}
	own := map[string]bool{}
	for _, d := range primary.ModelManager.Dirs {
		own[d.ID] = true
	}
	var external []config.ModelManagerDir
	for _, d := range merged {
		if own[d.ID] {
			continue
		}
		i := slices.IndexFunc(want, func(n config.ModelManagerDir) bool { return n.ID == d.ID })
		if i < 0 || want[i] != d {
			return nil, nil, fmt.Errorf("disk %s is defined in a -config-dir file; edit it there", d.ID)
		}
		external = append(external, d)
	}
	for _, d := range want {
		if !slices.Contains(external, d) {
			write = append(write, d)
		}
	}
	return write, append(slices.Clone(write), external...), nil
}

// ownKVTypes removes from each template the KV types -config-dir files
// append, so writing the primary does not repeat them. Those must come back
// unchanged, at the end of the list.
func (m *Manager) ownKVTypes(want map[string]config.ModelManagerTemplate) (map[string]config.ModelManagerTemplate, error) {
	added, err := m.fragmentKVTypes()
	if err != nil {
		return nil, err
	}
	out := make(map[string]config.ModelManagerTemplate, len(want))
	for name, t := range want {
		if a := added[name]; len(a) > 0 {
			if len(t.KVTypes) < len(a) || !slices.Equal(t.KVTypes[len(t.KVTypes)-len(a):], a) {
				return nil, fmt.Errorf("template %s: KV types %v come from a -config-dir file; edit them there", name, a)
			}
			t.KVTypes = t.KVTypes[:len(t.KVTypes)-len(a)]
		}
		out[name] = t
	}
	return out, nil
}

// fragmentKVTypes reads the KV types each -config-dir file adds to a
// template, in the loader's order.
func (m *Manager) fragmentKVTypes() (map[string][]string, error) {
	out := map[string][]string{}
	if m.configDir == "" {
		return out, nil
	}
	entries, err := os.ReadDir(m.configDir)
	if err != nil {
		return nil, err
	}
	primary, _ := filepath.Abs(m.configPath)
	for _, e := range entries { // ReadDir sorts by name, as the loader does
		name := e.Name()
		path := filepath.Join(m.configDir, name)
		if abs, _ := filepath.Abs(path); e.IsDir() || abs == primary || !(strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		// Parse as the loader does, ${env.VAR} values substituted.
		text, err := config.SubstituteEnvMacros(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		var f struct {
			ModelManager struct {
				Templates map[string]struct {
					KVTypes []string `yaml:"kvTypes"`
				} `yaml:"templates"`
			} `yaml:"modelManager"`
		}
		if err := yaml.Unmarshal([]byte(text), &f); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for t, v := range f.ModelManager.Templates {
			out[t] = append(out[t], v.KVTypes...)
		}
	}
	return out, nil
}

func templateNames(s settings) []string {
	var n []string
	for k := range s.Templates {
		n = append(n, k)
	}
	slices.Sort(n)
	return n
}

// replaceSettings rewrites only the editable keys of the modelManager block;
// the rest of the file stays byte for byte.
func replaceSettings(raw []byte, s settings) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("config is not a single YAML mapping")
	}
	root := doc.Content[0]
	lines := strings.SplitAfter(string(raw), "\n")
	idx := -1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "modelManager" {
			idx = i
		}
	}
	if idx < 0 || root.Content[idx+1].Kind != yaml.MappingNode {
		return nil, errors.New("no modelManager block in the config")
	}
	from, to := root.Content[idx].Line, len(lines)+1
	if idx+2 < len(root.Content) {
		to = root.Content[idx+2].Line
		for to > 1 && strings.HasPrefix(strings.TrimSpace(lines[to-2]), "#") {
			to--
		}
	}
	// Keep the blank lines before the next key, and unindented comments
	// that close the file.
	for to-1 > from {
		l := lines[to-2]
		if strings.TrimSpace(l) != "" && !(idx+2 >= len(root.Content) && strings.HasPrefix(l, "#")) {
			break
		}
		to--
	}

	var fresh yaml.Node
	if err := fresh.Encode(s); err != nil {
		return nil, err
	}
	block := root.Content[idx+1]
	for i := 0; i+1 < len(fresh.Content); i += 2 {
		k, v := fresh.Content[i], fresh.Content[i+1]
		if v.Kind == yaml.SequenceNode && k.Value == "dirs" {
			for _, d := range v.Content {
				d.Style = yaml.FlowStyle
			}
		}
		if v.Kind == yaml.SequenceNode && (k.Value == "allowedFlags" || len(v.Content) == 0) {
			v.Style = yaml.FlowStyle
		}
		if k.Value == "templates" && len(s.Templates) == 0 && child(block, "templates") == nil {
			continue
		}
		// Read-only here; writing the merged list would repeat what
		// -config-dir files add.
		if k.Value == "allowedFlags" {
			continue
		}
		if k.Value == "templates" {
			for j := 1; j < len(v.Content); j += 2 {
				if kv := child(v.Content[j], "kvTypes"); kv != nil {
					kv.Style = yaml.FlowStyle
				}
			}
			// Patch the templates the form shows, field by field; entries it
			// does not show (their command is in a -config-dir file) stay.
			if old := child(block, "templates"); old != nil && old.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(v.Content); j += 2 {
					name, entry := v.Content[j], v.Content[j+1]
					cur := child(old, name.Value)
					if cur == nil || cur.Kind != yaml.MappingNode {
						old.Content = append(old.Content, name, entry)
						continue
					}
					for f := 0; f+1 < len(entry.Content); f += 2 {
						if fk, fv := entry.Content[f], entry.Content[f+1]; fk.Value != "cmd" {
							if prev := child(cur, fk.Value); prev != nil {
								*prev = *fv
							} else {
								cur.Content = append(cur.Content, fk, fv)
							}
						}
					}
				}
				continue
			}
		}
		if old := child(block, k.Value); old != nil {
			*old = *v
		} else {
			block.Content = append(block.Content, k, v)
		}
	}
	key := *root.Content[idx]
	key.HeadComment = ""
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{&key, block}}); err != nil {
		return nil, err
	}
	out := strings.Join(lines[:from-1], "") + buf.String() + strings.Join(lines[to-1:], "")

	// Everything outside the editable keys must be unchanged.
	var before, after map[string]any
	if err := yaml.Unmarshal(raw, &before); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal([]byte(out), &after); err != nil {
		return nil, fmt.Errorf("edited YAML does not parse: %w", err)
	}
	bm, _ := before["modelManager"].(map[string]any)
	am, _ := after["modelManager"].(map[string]any)
	for _, k := range []string{"dirs", "vramGiB", "ramGiB", "freeMarginPercent", "downloadLimitMBps", "templates"} {
		delete(bm, k)
		delete(am, k)
	}
	if !reflect.DeepEqual(before, after) {
		return nil, errors.New("saving would change other parts of the config; edit it by hand")
	}
	return []byte(out), nil
}

func (m *Manager) startupFlags() Startup {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.startup
}

// Load from the original sources without writing to a read-only mount.
func (m *Manager) snapshot(raw []byte) (config.Config, error) {
	cfg, err := config.LoadConfigSources(m.configPath, m.configDir)
	if err != nil {
		return cfg, err
	}
	return m.verifySnapshot(raw, cfg)
}

func (m *Manager) snapshotForReadOnly(raw []byte, running config.Config) (config.Config, error) {
	cfg, err := config.LoadConfigSourcesForReadOnly(m.configPath, m.configDir, running)
	if err != nil {
		return cfg, err
	}
	return m.verifySnapshot(raw, cfg)
}

func (m *Manager) verifySnapshot(raw []byte, cfg config.Config) (config.Config, error) {
	now, err := m.readConfig()
	if err != nil || !bytes.Equal(raw, now) {
		return cfg, errors.New("configuration changed while reading")
	}
	return cfg, nil
}
