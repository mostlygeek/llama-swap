package modelmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

type editRequest struct {
	ID               string            `json:"id"`
	Base             string            `json:"base"`
	Changes          map[string]string `json:"changes"`
	Preview          string            `json:"preview"`
	ConfirmDivergent bool              `json:"confirmDivergent,omitempty"`
}
type editForm struct {
	ID        string              `json:"id"`
	Base      string              `json:"base"`
	Values    map[string]string   `json:"values"`
	Choices   map[string][]string `json:"choices"`
	Divergent []string            `json:"divergent,omitempty"`
}

var errStaleEdit = errors.New("configuration changed since the edit was opened")
var errUnsafeEdit = errors.New("edit contains an unsupported or unsafe change")
var staleEdit = errStaleEdit
var unsafeEdit = errUnsafeEdit

func (m *Manager) handleEdit(w http.ResponseWriter, r *http.Request, actor string, cfg config.Config, path string) {
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, 500, errors.New("cannot read configuration"))
		return
	}
	var req editRequest
	if path == "/edit" {
		req.ID = r.URL.Query().Get("id")
	} else {
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || len(req.Changes) == 0 {
			writeErr(w, 400, unsafeEdit)
			return
		}
		if req.Base != sha(raw) {
			writeErr(w, 409, staleEdit)
			return
		}
	}
	modelIDs := []string{req.ID}
	mc, ok := cfg.Models[req.ID]
	var doc yaml.Node
	if !ok || yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
		writeErr(w, 400, unsafeEdit)
		return
	}
	n := child(child(doc.Content[0], "models"), modelIDs[0])
	if n == nil || n.Kind != yaml.MappingNode || n.Style&yaml.FlowStyle != 0 || n.Anchor != "" || child(n, "<<") != nil {
		writeErr(w, 400, errors.New("only models written as blocks in the main configuration can be edited"))
		return
	}
	groups := fileGroupSpecs(raw)
	templates := editTemplates(doc.Content[0], cfg.ModelManager)
	form := newEditForm(modelIDs[0], raw, n, cfg, groups, templates, path == "/edit" || req.Changes["projector"] != "")
	form.ID = req.ID
	if path == "/edit" {
		writeJSON(w, 200, form)
		return
	}
	var next []byte
	next, err = form.patch(raw, n, cfg, groups, templates, req.Changes)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	wanted, err := m.loadCandidate(m.configPath, next)
	if err != nil {
		writeErr(w, 400, errors.New("edited configuration failed validation"))
		return
	}
	// Fail closed if YAML anchors or config overlays affect another model.
	if len(cfg.Models) != len(wanted.Models) {
		writeErr(w, 409, staleEdit)
		return
	}
	for id, other := range cfg.Models {
		if !slices.Contains(modelIDs, id) && !reflect.DeepEqual(other, wanted.Models[id]) {
			writeErr(w, 409, staleEdit)
			return
		}
	}
	targets := make([]config.ModelConfig, len(modelIDs))
	changed := false
	for i, id := range modelIDs {
		targets[i] = wanted.Models[id]
		if !reflect.DeepEqual(cfg.Models[id], targets[i]) {
			changed = true
		}
		if !validLaunchEdit(cfg.Models[id], targets[i], req.Changes) {
			writeErr(w, 400, unsafeEdit)
			return
		}
	}
	if !changed && reflect.DeepEqual(cfg.Routing, wanted.Routing) {
		writeErr(w, 400, errors.New("no effective changes"))
		return
	}
	// Bind the reviewed result to the resolved model as well as the YAML.
	digest := sha([]byte(sha(next) + inlineJSON(req.Changes) + inlineJSON(targets)))
	if path == "/edit/preview" {
		result := map[string]any{"preview": digest}
		if mc.Cmd != targets[0].Cmd {
			result["memory"] = m.editMemory(targets[0].Cmd, cfg.ModelManager)
		}
		writeJSON(w, 200, result)
		return
	}
	if digest != req.Preview {
		writeErr(w, 409, staleEdit)
		return
	}
	t, err := m.queue.add("edit", req.ID, actor, func(ctx context.Context, t *Task) (any, error) {
		if err := m.waitIdle(ctx, t); err != nil {
			return nil, err
		}
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t, action: "edit", detail: map[string]any{"model": req.ID, "models": modelIDs, "fields": slices.Sorted(maps.Keys(req.Changes))},
			edit: func(current []byte) ([]byte, error) {
				if sha(current) != req.Base {
					return nil, staleEdit
				}
				return next, ctx.Err()
			},
			check: func(c config.Config) error {
				for i, id := range modelIDs {
					if !reflect.DeepEqual(c.Models[id], targets[i]) {
						return staleEdit
					}
				}
				if !reflect.DeepEqual(c.Routing, wanted.Routing) {
					return staleEdit
				}
				return ctx.Err()
			},
			done: func(c config.Config) bool {
				for i, id := range modelIDs {
					if !reflect.DeepEqual(c.Models[id], targets[i]) {
						return false
					}
				}
				return reflect.DeepEqual(c.Routing, wanted.Routing)
			}})
		return map[string]string{"backup": backup}, err
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, 202, t)
}

func (m *Manager) editMemory(cmd string, mm config.ModelManagerConfig) any {
	model, proj, ctx, kv := launchArgs(cmd)
	if !strings.HasSuffix(strings.ToLower(model), ".gguf") {
		return nil
	}
	// The estimator currently assumes one precision for both caches.
	args, _ := config.SanitizeCommand(cmd)
	value, ok := editValue(args, editFlags["cacheV"])
	if value == "" {
		value = "f16"
	}
	if !ok || value != kv {
		return nil
	}
	parts, _, err := localHeaders(model)
	if err != nil || len(parts) == 0 {
		return nil
	}
	if ctx == 0 {
		ctx = int(metaInt(parts[0].Meta, parts[0].Arch+".context_length"))
	}
	var size int64
	if proj != "" {
		fi, err := os.Stat(proj)
		if err != nil {
			return nil
		}
		size = fi.Size()
	}
	v, r, _, _ := m.limits(mm)
	e, err := estimate(parts, size, ctx, kv, v, r, cmd)
	if err != nil {
		return nil
	}
	return map[string]any{"vram": toMiB(e.VRAMGiB), "ram": toMiB(e.RAMGiB), "fit": e.Fit, "train": e.TrainCtx, "ctx": ctx}
}
