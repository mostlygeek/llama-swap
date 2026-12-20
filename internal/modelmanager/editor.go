package modelmanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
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

func (m *Manager) editContext(w http.ResponseWriter, r *http.Request, cfg config.Config) {
	var req struct {
		ID      string            `json:"id"`
		Base    string            `json:"base"`
		Changes map[string]string `json:"changes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeErr(w, http.StatusBadRequest, errUnsafeEdit)
		return
	}
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("cannot read configuration"))
		return
	}
	if req.Base != sha(raw) {
		writeErr(w, http.StatusConflict, staleEdit)
		return
	}
	modelCfg, ok := cfg.Models[req.ID]
	if !ok {
		writeErr(w, http.StatusBadRequest, errUnsafeEdit)
		return
	}
	if len(req.Changes) > 0 {
		var doc yaml.Node
		if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 {
			writeErr(w, http.StatusBadRequest, errUnsafeEdit)
			return
		}
		n := child(child(doc.Content[0], "models"), req.ID)
		groups := fileGroupSpecs(raw)
		templates := editTemplates(doc.Content[0], cfg.ModelManager)
		form := newEditForm(req.ID, raw, n, cfg, groups, templates, true)
		launchChanges := map[string]string{}
		for key, value := range req.Changes {
			if key == "template" || key == "context" || key == "cacheK" || key == "cacheV" || key == "projector" {
				launchChanges[key] = value
			}
		}
		if len(launchChanges) > 0 {
			next, patchErr := form.patch(raw, n, cfg, groups, templates, launchChanges)
			if patchErr != nil {
				writeErr(w, http.StatusBadRequest, errUnsafeEdit)
				return
			}
			candidate, loadErr := m.loadCandidate(m.configPath, next)
			if loadErr != nil {
				writeErr(w, http.StatusBadRequest, errUnsafeEdit)
				return
			}
			modelCfg = candidate.Models[req.ID]
		}
	}
	args, err := config.SanitizeCommand(modelCfg.Cmd)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errUnsafeEdit)
		return
	}
	model, projector, _, kv := launchArgs(modelCfg.Cmd)
	if model == "" || !strings.HasSuffix(strings.ToLower(model), ".gguf") {
		writeErr(w, http.StatusBadRequest, errors.New("automatic context requires a local GGUF model"))
		return
	}
	k, kok := editValue(args, editFlags["cacheK"])
	v, vok := editValue(args, editFlags["cacheV"])
	if kok && vok && k != "" && v != "" && k != v {
		writeErr(w, http.StatusBadRequest, errors.New("automatic context cannot estimate mixed K/V cache precisions"))
		return
	}
	if vok && v != "" {
		kv = v
	}
	parts, _, err := localHeaders(model)
	if err != nil || len(parts) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("cannot inspect the model GGUF"))
		return
	}
	var projSize int64
	if projector != "" {
		if info, statErr := os.Stat(projector); statErr == nil {
			projSize = info.Size()
		}
	}
	templateMax := 262144
	bestPrefix := -1
	for _, tpl := range cfg.ModelManager.Templates {
		prefix := strings.Join(strings.Fields(tpl.Cmd), " ")
		if len(prefix) > bestPrefix && strings.HasPrefix(strings.TrimSpace(modelCfg.Cmd), prefix+" ") && tpl.MaxCtx > 0 {
			templateMax = tpl.MaxCtx
			bestPrefix = len(prefix)
		}
	}
	ctx, err := m.chooseContext(cfg, cfg.ModelManager, "", templateMax, parts, projSize, kv, modelCfg.Cmd, "gpu", 5)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	result := map[string]any{"context": ctx}
	if modelCfg.Placement != nil {
		cmd := commandWithContext(modelCfg.Cmd, ctx)
		vram, ram, _, _ := m.limits(cfg.ModelManager)
		e, estimateErr := estimate(parts, projSize, ctx, kv, vram, ram, cmd)
		if estimateErr != nil {
			writeErr(w, http.StatusBadRequest, estimateErr)
			return
		}
		estimateMiB := e.VRAMGiB * 1024
		result["placementSingleMiB"] = int64(math.Ceil(estimateMiB)) + placementMemoryMarginMiB(estimateMiB)
	}
	writeJSON(w, http.StatusOK, result)
}

func commandWithContext(cmd string, ctx int) string {
	args, err := config.SanitizeCommand(cmd)
	if err != nil {
		return cmd
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-c" || args[i] == "--ctx-size" {
			args[i+1] = strconv.Itoa(ctx)
			return strings.Join(args, " ")
		}
	}
	return strings.Join(append(args, "-c", strconv.Itoa(ctx)), " ")
}

var errStaleEdit = errors.New("configuration changed since the edit was opened")
var errUnsafeEdit = errors.New("edit contains an unsupported or unsafe change")
var staleEdit = errStaleEdit
var unsafeEdit = errUnsafeEdit

func (m *Manager) handleEdit(w http.ResponseWriter, r *http.Request, actor string, cfg config.Config, path string) {
	if path == "/edit/context" {
		m.editContext(w, r, cfg)
		return
	}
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
		releaseConfig, err := m.waitIdle(ctx, t)
		if err != nil {
			return nil, err
		}
		defer releaseConfig()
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
