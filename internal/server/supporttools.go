package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"time"

	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/store"
)

type supportProvider struct{ server *Server }
type managerKeyContext struct{}

var absolutePathPattern = regexp.MustCompile(`(?:[A-Za-z]:[\\/]|/)[^\s,;]+`)

func safeModelName(value any) any {
	name, ok := value.(string)
	if !ok || name == "" {
		return value
	}
	if filepath.IsAbs(name) || (len(name) > 2 && name[1] == ':' && (name[2] == '/' || name[2] == '\\')) {
		return filepath.Base(name)
	}
	return name
}

func safeReason(value any) any {
	text, ok := value.(string)
	if !ok {
		return value
	}
	return absolutePathPattern.ReplaceAllString(text, "[path]")
}

func newSupportProvider(s *Server) *supportProvider   { return &supportProvider{server: s} }
func (*supportProvider) ID() string                   { return "support" }
func (*supportProvider) Shutdown(time.Duration) error { return nil }

func supportTool(name, title, description string) mcptools.Tool {
	return mcptools.Tool{Name: name, Title: title, Description: description, InputSchema: map[string]any{"type": "object", "properties": map[string]any{}}, Annotations: &mcptools.Annotations{ReadOnlyHint: true, IdempotentHint: true}}
}

func (p *supportProvider) Tools(context.Context) ([]mcptools.Tool, error) {
	return []mcptools.Tool{
		supportTool("gpu_status", "GPU status", "Summarize model placement, GPU assignments, and queued requests without exposing client request data."),
		supportTool("registered_models", "Registered models", "List registered models with runtime state, assigned GPUs, context length, and configured memory."),
		supportTool("model_manager_tasks", "Model Manager tasks", "Show task kind, state, and byte progress. Requires the Model Manager session credential."),
		supportTool("storage_status", "Model storage", "Show configured storage capacity and leftover sizes. Requires the Model Manager session credential."),
		supportTool("recent_errors", "Recent errors", "Summarize recent failed requests by model and status without request paths or request text."),
	}, nil
}

func (p *supportProvider) Call(ctx context.Context, name string, _ map[string]json.RawMessage) (mcptools.Result, error) {
	var value any
	var err error
	switch name {
	case "gpu_status":
		value, err = p.gpuStatus(ctx)
	case "registered_models":
		value = p.registeredModels(ctx)
	case "model_manager_tasks":
		value, err = p.managerJSON(ctx, "/api/manager/tasks", func(v any) any {
			items, _ := v.([]any)
			out := make([]map[string]any, 0, len(items))
			for _, item := range items {
				t, _ := item.(map[string]any)
				if t == nil {
					continue
				}
				out = append(out, map[string]any{"id": t["id"], "kind": t["kind"], "state": t["state"], "bytesDone": t["bytesDone"], "bytesTotal": t["bytesTotal"]})
			}
			return out
		})
	case "storage_status":
		value, err = p.storageSummary(ctx)
	case "recent_errors":
		value, err = p.recentErrors(ctx)
	default:
		return mcptools.Result{}, fmt.Errorf("unknown support tool %q", name)
	}
	if err != nil {
		return mcptools.Result{Content: err.Error(), IsError: true}, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return mcptools.Result{Content: "Could not summarize the requested status.", IsError: true}, nil
	}
	return mcptools.Result{Content: string(data)}, nil
}

func (p *supportProvider) storageSummary(ctx context.Context) (any, error) {
	return p.managerJSON(ctx, "/api/manager/storage", func(v any) any {
		root, _ := v.(map[string]any)
		items, _ := root["devices"].([]any)
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			d, _ := item.(map[string]any)
			if d == nil {
				continue
			}
			out = append(out, map[string]any{"totalBytes": d["totalBytes"], "freeBytes": d["freeBytes"], "inUseBytes": d["inUseBytes"], "leftoverBytes": d["leftoverBytes"]})
		}
		return out
	})
}

func (p *supportProvider) gpuStatus(ctx context.Context) (any, error) {
	control, ok := p.server.local.(router.ManualPlacementRouter)
	if !ok {
		return map[string]any{"available": false, "message": "GPU placement status is not available on this router."}, nil
	}
	status, err := control.PlacementStatus(ctx)
	if err != nil {
		return nil, errorsSafe("GPU placement status is unavailable")
	}
	data, err := json.Marshal(status)
	if err != nil {
		return nil, errorsSafe("GPU placement status is unavailable")
	}
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return nil, errorsSafe("GPU placement status is unavailable")
	}
	return curatePlacement(raw), nil
}

func curatePlacement(raw map[string]any) map[string]any {
	gpus, _ := raw["gpus"].([]any)
	outGPUs := make([]map[string]any, 0, len(gpus))
	for _, value := range gpus {
		gpu, _ := value.(map[string]any)
		if gpu == nil {
			continue
		}
		outGPUs = append(outGPUs, map[string]any{"uuid": gpu["uuid"], "capacityBytes": gpu["capacityBytes"], "usedBytes": gpu["usedBytes"], "reservedBytes": gpu["reservedBytes"], "effectiveBytes": gpu["effectiveBytes"], "loadPercent": gpu["loadPercent"], "fresh": gpu["fresh"]})
	}
	models, _ := raw["models"].([]any)
	outModels := make([]map[string]any, 0, len(models))
	for _, value := range models {
		m, _ := value.(map[string]any)
		if m == nil {
			continue
		}
		outModels = append(outModels, map[string]any{"model": safeModelName(m["model"]), "state": m["state"], "gpus": m["gpus"], "reason": safeReason(m["reason"])})
	}
	instances, _ := raw["instances"].([]any)
	outInstances := make([]map[string]any, 0, len(instances))
	for _, value := range instances {
		m, _ := value.(map[string]any)
		if m == nil {
			continue
		}
		outInstances = append(outInstances, map[string]any{"model": safeModelName(m["model"]), "state": m["state"], "gpus": m["gpus"], "active": m["active"], "slots": m["slots"]})
	}
	requests, _ := raw["requests"].([]any)
	outRequests := make([]map[string]any, 0, len(requests))
	for _, value := range requests {
		m, _ := value.(map[string]any)
		if m == nil {
			continue
		}
		outRequests = append(outRequests, map[string]any{"model": safeModelName(m["model"]), "state": m["state"], "reason": safeReason(m["reason"])})
	}
	return map[string]any{"gpus": outGPUs, "models": outModels, "instances": outInstances, "queued": outRequests}
}

func (p *supportProvider) registeredModels(ctx context.Context) any {
	placement, _ := p.gpuStatus(ctx)
	var gpuByModel = map[string][]string{}
	if root, ok := placement.(map[string]any); ok {
		if instances, ok := root["instances"].([]map[string]any); ok {
			for _, instance := range instances {
				modelID, _ := instance["model"].(string)
				if gpus, ok := instance["gpus"].([]any); ok {
					for _, gpu := range gpus {
						if gpuID, ok := gpu.(string); ok {
							gpuByModel[modelID] = append(gpuByModel[modelID], gpuID)
						}
					}
				}
			}
		}
	}
	models := p.server.modelStatus()
	out := make([]map[string]any, 0, len(models))
	for _, model := range models {
		if model.PeerID != "" {
			continue
		}
		mc := p.server.cfg.Models[model.Id]
		entry := map[string]any{"id": safeModelName(model.Id), "state": model.State, "contextTokens": model.ContextLength, "gpus": gpuByModel[model.Id]}
		if len(mc.Capacities) > 0 {
			entry["capacityPools"] = mc.Capacities
		}
		if mc.Placement != nil {
			entry["memoryMiB"] = mc.Placement.SingleMiB
			entry["splitMemoryMiB"] = mc.Placement.SplitMiB
		}
		out = append(out, entry)
	}
	return out
}

func (p *supportProvider) managerJSON(ctx context.Context, path string, selectValue func(any) any) (any, error) {
	key, _ := ctx.Value(managerKeyContext{}).(string)
	if key == "" {
		return nil, errorsSafe("Sign in to Model Manager to view this information.")
	}
	if p.server.manager == nil {
		return nil, errorsSafe("Model Manager is unavailable.")
	}
	req := httptest.NewRequest(http.MethodGet, "http://llama-swap"+path, nil)
	req.Header.Set("X-Manager-Key", key)
	response := httptest.NewRecorder()
	p.server.manager.ServeHTTP(response, req)
	if response.Code == http.StatusUnauthorized || response.Code == http.StatusForbidden {
		return nil, errorsSafe("Sign in to Model Manager to view this information.")
	}
	if response.Code < 200 || response.Code >= 300 {
		return nil, errorsSafe("Model Manager status is unavailable.")
	}
	var value any
	if json.NewDecoder(response.Body).Decode(&value) != nil {
		return nil, errorsSafe("Model Manager status is unavailable.")
	}
	return selectValue(value), nil
}

func (p *supportProvider) recentErrors(ctx context.Context) (any, error) {
	page, err := p.server.store.Activity().List(ctx, store.ActivityQuery{ActivityFilter: store.ActivityFilter{Start: time.Now().Add(-24 * time.Hour)}, Limit: 25, Page: 1, Sort: "id", Order: "desc"})
	if err != nil {
		return nil, errorsSafe("Recent request errors are unavailable.")
	}
	type safeError struct {
		Model  string `json:"model"`
		Status int    `json:"status"`
		Time   string `json:"time"`
	}
	items := make([]safeError, 0, 10)
	for _, item := range page.Data {
		if item.RespStatusCode < 400 && item.ErrorMsg == "" {
			continue
		}
		name, _ := safeModelName(item.Model).(string)
		items = append(items, safeError{Model: name, Status: item.RespStatusCode, Time: item.Timestamp.UTC().Format(time.RFC3339)})
		if len(items) == 5 {
			break
		}
	}
	return items, nil
}

func errorsSafe(message string) error { return fmt.Errorf("%s", message) }
