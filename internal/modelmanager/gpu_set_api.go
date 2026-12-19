package modelmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

type gpuSetConvertRequest struct {
	ID       string            `json:"id"`
	Mode     string            `json:"mode"` // auto | fixed
	GPUPools map[string]string `json:"gpuPools"`
}

func (m *Manager) handleGPUSetConvert(w http.ResponseWriter, r *http.Request, actor string, cfg config.Config) {
	var req gpuSetConvertRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, 400, err)
		return
	}
	if req.ID == "" || (req.Mode != "auto" && req.Mode != "fixed") {
		writeErr(w, 400, errors.New("id and mode (auto or fixed) are required"))
		return
	}
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	var next []byte
	if req.Mode == "auto" {
		model, ok := cfg.Models[req.ID]
		if !ok {
			writeErr(w, 400, fmt.Errorf("model %q does not exist", req.ID))
			return
		}
		if _, exists := cfg.Selectors[req.ID]; exists {
			writeErr(w, 400, fmt.Errorf("%q is already a selector", req.ID))
			return
		}
		path, projector, ctx, kv := launchArgs(model.Cmd)
		if !strings.HasSuffix(strings.ToLower(path), ".gguf") {
			writeErr(w, 400, errors.New("automatic GPU conversion requires a registered local GGUF model"))
			return
		}
		if ctx == 0 {
			parts, _, e := localHeaders(path)
			if e != nil {
				writeErr(w, 400, e)
				return
			}
			ctx = int(metaInt(parts[0].Meta, parts[0].Arch+".context_length"))
		}
		var projectorBytes int64
		if projector != "" {
			if fi, e := os.Stat(projector); e == nil {
				projectorBytes = fi.Size()
			}
		}
		copies, e := m.planGPUModels(cfg, RegisterRequest{Name: req.ID, GPU: "auto", GPUPools: req.GPUPools}, path, ctx, kv, projectorBytes, model.Cmd)
		if e != nil {
			writeErr(w, 400, e)
			return
		}
		next, err = convertModelToGPUSet(raw, cfg, req.ID, copies)
	} else {
		next, err = convertGPUSetToFixed(raw, cfg, req.ID)
	}
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	wanted, err := m.loadCandidate(m.configPath, next)
	if err != nil {
		writeErr(w, 400, fmt.Errorf("converted configuration failed validation: %w", err))
		return
	}
	t, err := m.queue.add("edit", "convert GPU set: "+req.ID, actor, func(ctx context.Context, t *Task) (any, error) {
		if err := m.waitIdle(ctx, t); err != nil {
			return nil, err
		}
		backup, err := m.changeConfig(actor, configChange{ctx: ctx, task: t, action: "gpu-set-convert", detail: map[string]any{"model": req.ID, "mode": req.Mode},
			edit: func(current []byte) ([]byte, error) {
				if sha(current) != sha(raw) {
					return nil, staleEdit
				}
				return next, ctx.Err()
			},
			check: func(current config.Config) error {
				if !reflect.DeepEqual(current.Models, wanted.Models) || !reflect.DeepEqual(current.Selectors, wanted.Selectors) || !reflect.DeepEqual(current.Routing, wanted.Routing) {
					return staleEdit
				}
				return ctx.Err()
			},
			done: func(current config.Config) bool {
				return reflect.DeepEqual(current.Models, wanted.Models) && reflect.DeepEqual(current.Selectors, wanted.Selectors) && reflect.DeepEqual(current.Routing, wanted.Routing)
			}})
		return map[string]string{"backup": backup}, err
	})
	if err != nil {
		writeQueueErr(w, t, err)
		return
	}
	writeJSON(w, http.StatusAccepted, t)
}
