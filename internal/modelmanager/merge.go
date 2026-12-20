package modelmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

type mergeRequest struct {
	Canonical string   `json:"canonical"`
	Others    []string `json:"others"`
	ConfigSHA string   `json:"configSha"`
	PlanSHA   string   `json:"planSha"`
}

type mergePreview struct {
	Canonical     string   `json:"canonical"`
	Aliases       []string `json:"aliases"`
	Removed       []string `json:"removed"`
	Diff          string   `json:"diff"`
	ConfigSHA     string   `json:"configSha"`
	PlanSHA       string   `json:"planSha"`
	ParallelSlots int      `json:"parallelSlots"`
	raw           []byte
}

func mergeParallelSlots(command string) int {
	args, err := config.SanitizeCommand(command)
	if err != nil {
		return 1
	}
	for i := 0; i < len(args); i++ {
		value := ""
		if args[i] == "-np" || args[i] == "--parallel" {
			if i+1 < len(args) {
				value = args[i+1]
			}
		} else if strings.HasPrefix(args[i], "-np=") {
			value = strings.TrimPrefix(args[i], "-np=")
		} else if strings.HasPrefix(args[i], "--parallel=") {
			value = strings.TrimPrefix(args[i], "--parallel=")
		}
		if n, err := strconv.Atoi(value); err == nil && n > 0 {
			return n
		}
	}
	return 1
}

type mergeSuggestion struct {
	Canonical string   `json:"canonical"`
	Others    []string `json:"others"`
	Shared    string   `json:"shared"`
}

func (m *Manager) handleMergeSuggestions(w http.ResponseWriter, cfg config.Config) {
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("cannot read configuration"))
		return
	}
	ids := slices.Sorted(maps.Keys(cfg.Models))
	suggestions := make([]mergeSuggestion, 0)
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			if _, err := m.planMerge(raw, cfg, mergeRequest{Canonical: a, Others: []string{b}}); err != nil {
				continue
			}
			suggestions = append(suggestions, mergeSuggestion{Canonical: a, Others: []string{b}, Shared: "Compatible registrations can share one server process"})
		}
	}
	writeJSON(w, http.StatusOK, suggestions)
}

func mergeReasoningCommand(command string) (normalized, mode string, err error) {
	args, err := config.SanitizeCommand(command)
	if err != nil {
		return "", "", err
	}
	var kept []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--reasoning" || strings.HasPrefix(arg, "--reasoning=") {
			if mode != "" {
				return "", "", errors.New("command has multiple reasoning flags")
			}
			if arg == "--reasoning" {
				if i+1 >= len(args) {
					return "", "", errors.New("reasoning flag has no value")
				}
				i++
				mode = args[i]
			} else {
				mode = strings.TrimPrefix(arg, "--reasoning=")
			}
			if mode != "on" && mode != "off" && mode != "auto" {
				return "", "", fmt.Errorf("unsupported reasoning mode %q", mode)
			}
			continue
		}
		kept = append(kept, arg)
	}
	return strings.Join(kept, " "), mode, nil
}

func mergeModelParams(canonical config.ModelConfig, ids []string, cfg config.Config) (config.ModelFilters, map[string]string, error) {
	filters := canonical.Filters
	filters.SetParamsByID = map[string]map[string]any{}
	modes := map[string]string{}
	for _, id := range ids {
		model := cfg.Models[id]
		_, mode, err := mergeReasoningCommand(model.Cmd)
		if err != nil {
			return config.ModelFilters{}, nil, fmt.Errorf("%s: %w", id, err)
		}
		for name, params := range model.Filters.SetParamsByID {
			if previous, exists := filters.SetParamsByID[name]; exists && !reflect.DeepEqual(previous, params) {
				return config.ModelFilters{}, nil, fmt.Errorf("request settings for %q conflict", name)
			}
			filters.SetParamsByID[name] = params
		}
		names := append([]string{id}, model.Aliases...)
		for _, name := range names {
			if mode == "on" || mode == "off" {
				params := mapsCloneAny(filters.SetParamsByID[name])
				kwargs, ok := params["chat_template_kwargs"].(map[string]any)
				if params["chat_template_kwargs"] != nil && !ok {
					return config.ModelFilters{}, nil, fmt.Errorf("request settings for %q use an unsupported chat_template_kwargs value", name)
				}
				kwargs = mapsCloneAny(kwargs)
				kwargs["enable_thinking"] = mode == "on"
				params["chat_template_kwargs"] = kwargs
				filters.SetParamsByID[name] = params
				modes[name] = mode
			}
		}
	}
	if len(filters.SetParamsByID) == 0 {
		filters.SetParamsByID = nil
	}
	return filters, modes, nil
}

func mapsCloneAny(source map[string]any) map[string]any {
	out := make(map[string]any, len(source)+1)
	for key, value := range source {
		if nested, ok := value.(map[string]any); ok {
			value = mapsCloneAny(nested)
		}
		out[key] = value
	}
	return out
}

func rawModelNode(raw []byte, id string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, errors.New("configuration is not valid YAML")
	}
	models := child(doc.Content[0], "models")
	model := child(models, id)
	if model == nil {
		return nil, fmt.Errorf("model %q is missing", id)
	}
	return yaml.Marshal(model)
}

func normalizeMergeProcess(model config.ModelConfig) (config.ModelConfig, error) {
	command, _, err := mergeReasoningCommand(model.Cmd)
	if err != nil {
		return model, err
	}
	args, err := config.SanitizeCommand(command)
	if err != nil {
		return model, err
	}
	port := ""
	var kept []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--port" || arg == "-p" {
			if i+1 >= len(args) || port != "" {
				return model, errors.New("command has an ambiguous listening port")
			}
			i++
			port = args[i]
			continue
		}
		if strings.HasPrefix(arg, "--port=") {
			if port != "" {
				return model, errors.New("command has multiple listening ports")
			}
			port = strings.TrimPrefix(arg, "--port=")
			continue
		}
		kept = append(kept, arg)
	}
	proxy := model.Proxy
	if port != "" {
		if _, err := strconv.Atoi(port); err != nil {
			return model, errors.New("listening port is not numeric")
		}
		u, err := url.Parse(proxy)
		if err != nil || u.Port() != port || (u.Hostname() != "localhost" && net.ParseIP(u.Hostname()) == nil) {
			return model, errors.New("listening port and proxy do not identify the same process")
		}
		u.Host = net.JoinHostPort(u.Hostname(), "PORT")
		proxy = u.String()
	}
	model.Cmd = strings.Join(kept, " ")
	model.Proxy = proxy
	model.Name, model.Description, model.UnloadAfter = "", "", 0
	if model.Placement != nil {
		placement := *model.Placement
		placement.SingleMiB = 0
		model.Placement = &placement
	}
	model.Aliases = nil
	model.Filters.SetParamsByID = nil
	return model, nil
}

func (m *Manager) planMerge(raw []byte, cfg config.Config, req mergeRequest) (*mergePreview, error) {
	if req.Canonical == "" || len(req.Others) == 0 {
		return nil, errors.New("choose a canonical model and at least one model to merge")
	}
	canonical, ok := cfg.Models[req.Canonical]
	if !ok {
		return nil, fmt.Errorf("model %q is not registered", req.Canonical)
	}
	ids := []string{req.Canonical}
	seen := map[string]bool{req.Canonical: true}
	for _, id := range req.Others {
		if id == req.Canonical || seen[id] {
			return nil, fmt.Errorf("duplicate model %q", id)
		}
		if _, ok := cfg.Models[id]; !ok {
			return nil, fmt.Errorf("model %q is not registered", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	maxSingleMiB := canonical.Placement
	if maxSingleMiB != nil {
		copy := *maxSingleMiB
		maxSingleMiB = &copy
	}
	for _, id := range req.Others {
		placement := cfg.Models[id].Placement
		if placement != nil && (maxSingleMiB == nil || placement.SingleMiB > maxSingleMiB.SingleMiB) {
			copy := *placement
			maxSingleMiB = &copy
		}
	}
	// Removing registrations can alter group membership or selector behavior.
	// A merge is safe only when every selected name participates identically.
	groups := map[string][]string{}
	for groupID, group := range cfg.Routing.Router.Settings.Groups {
		for _, id := range ids {
			if slices.Contains(group.Members, id) {
				groups[id] = append(groups[id], groupID)
			}
		}
	}
	for _, id := range req.Others {
		if !slices.Equal(groups[req.Canonical], groups[id]) {
			return nil, fmt.Errorf("%s cannot be merged: group memberships differ", id)
		}
	}
	for selectorID, selector := range cfg.Selectors {
		for _, target := range selector.Targets {
			for _, id := range req.Others {
				if target == id {
					return nil, fmt.Errorf("%s cannot be merged: selector %q targets this registration", id, selectorID)
				}
			}
		}
	}
	base, err := normalizeMergeProcess(canonical)
	if err != nil {
		return nil, err
	}
	for _, id := range req.Others {
		candidate, err := normalizeMergeProcess(cfg.Models[id])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		if !reflect.DeepEqual(base, candidate) {
			return nil, fmt.Errorf("%s cannot be merged: its command or process settings differ beyond reasoning and request parameters", id)
		}
	}
	filters, modes, err := mergeModelParams(canonical, ids, cfg)
	if err != nil {
		return nil, err
	}
	aliases := append([]string(nil), canonical.Aliases...)
	for _, id := range req.Others {
		aliases = append(aliases, id)
		aliases = append(aliases, cfg.Models[id].Aliases...)
	}
	if len(aliases) > 0 {
		seenAliases := map[string]bool{req.Canonical: true}
		for _, alias := range aliases {
			if seenAliases[alias] {
				return nil, fmt.Errorf("duplicate merged name %q", alias)
			}
			seenAliases[alias] = true
		}
	}
	var rawDoc yaml.Node
	if yaml.Unmarshal(raw, &rawDoc) != nil || len(rawDoc.Content) != 1 {
		return nil, errors.New("configuration is not valid YAML")
	}
	modelNode := child(child(rawDoc.Content[0], "models"), req.Canonical)
	cmdNode := child(modelNode, "cmd")
	if cmdNode == nil || cmdNode.Kind != yaml.ScalarNode || cmdNode.Anchor != "" || child(modelNode, "<<") != nil {
		return nil, errors.New("canonical model command is not safely editable")
	}
	cleanCmd, _, err := mergeReasoningCommand(cmdNode.Value)
	if err != nil {
		return nil, err
	}
	filtersValue := map[string]any{}
	if filters.StripParams != "" {
		filtersValue["stripParams"] = filters.StripParams
	}
	if len(filters.SetParams) > 0 {
		filtersValue["setParams"] = filters.SetParams
	}
	if len(filters.SetParamsByID) > 0 {
		filtersValue["setParamsByID"] = filters.SetParamsByID
	}
	fields := map[string]map[string]string{req.Canonical: {
		"aliases": inlineJSON(aliases),
		"filters": inlineJSON(filtersValue),
	}}
	if maxSingleMiB != nil {
		var placementNode yaml.Node
		if err := placementNode.Encode(maxSingleMiB); err != nil {
			return nil, err
		}
		placementNode.Style = yaml.FlowStyle
		placementYAML, err := yaml.Marshal(&placementNode)
		if err != nil {
			return nil, err
		}
		fields[req.Canonical]["placement"] = strings.TrimSpace(string(placementYAML))
	}
	updated, err := setRouting(raw, routingRequest{commands: map[string]string{req.Canonical: cleanCmd}, fields: fields})
	if err != nil {
		return nil, err
	}
	updated, err = removeModels(updated, req.Others)
	if err != nil {
		return nil, err
	}
	candidate, err := m.loadCandidate(m.configPath, updated)
	if err != nil {
		return nil, fmt.Errorf("merged config failed validation: %w", err)
	}
	if len(candidate.Models) != len(cfg.Models)-len(req.Others) {
		return nil, errors.New("merge would change unrelated model registrations")
	}
	for id := range cfg.Models {
		if seen[id] {
			continue
		}
		before, beforeErr := rawModelNode(raw, id)
		after, afterErr := rawModelNode(updated, id)
		if beforeErr != nil || afterErr != nil || !bytes.Equal(before, after) {
			return nil, fmt.Errorf("merge would change unrelated model %q", id)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Keep %s as the shared process.\n", req.Canonical)
	fmt.Fprintf(&b, "Preserve request names as aliases: %s.\n", strings.Join(aliases, ", "))
	fmt.Fprintf(&b, "Remove duplicate processes: %s.\n", strings.Join(req.Others, ", "))
	fmt.Fprintf(&b, "Use one launch command without --reasoning: %s\n", cleanCmd)
	fmt.Fprintf(&b, "Shared process parallel slots (-np): %d.\n", mergeParallelSlots(cleanCmd))
	if canonical.UnloadAfter != cfg.Models[req.Others[0]].UnloadAfter || canonical.Name != cfg.Models[req.Others[0]].Name || canonical.Description != cfg.Models[req.Others[0]].Description {
		fmt.Fprintf(&b, "Keep name, description and idle timeout from %s.\n", req.Canonical)
	}
	if maxSingleMiB != nil {
		fmt.Fprintf(&b, "Shared placement.singleMiB: %d MiB (largest selected reservation).\n", maxSingleMiB.SingleMiB)
	}
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		fmt.Fprintf(&b, "- %s: reasoning %s\n", name, modes[name])
	}
	for _, name := range slices.Sorted(maps.Keys(filters.SetParamsByID)) {
		fmt.Fprintf(&b, "- %s: request parameters %s\n", name, inlineJSON(filters.SetParamsByID[name]))
	}
	return &mergePreview{Canonical: req.Canonical, Aliases: aliases, Removed: slices.Clone(req.Others), Diff: b.String(), ConfigSHA: sha(raw), PlanSHA: sha(updated), ParallelSlots: mergeParallelSlots(cleanCmd), raw: updated}, nil
}

func (m *Manager) handleMerge(w http.ResponseWriter, r *http.Request, actor, path string) {
	var req mergeRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
		writeErr(w, http.StatusBadRequest, errors.New("invalid merge request"))
		return
	}
	raw, err := m.readConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, errors.New("cannot read configuration"))
		return
	}
	if req.ConfigSHA != "" && req.ConfigSHA != sha(raw) {
		writeErr(w, http.StatusConflict, staleEdit)
		return
	}
	cfg, err := m.snapshot(raw)
	if err != nil {
		writeErr(w, http.StatusConflict, staleEdit)
		return
	}
	plan, err := m.planMerge(raw, cfg, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if path == "/merge/preview" {
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if req.ConfigSHA != plan.ConfigSHA || req.PlanSHA != plan.PlanSHA {
		writeErr(w, http.StatusConflict, staleEdit)
		return
	}
	title := "Merge registrations into " + req.Canonical
	task, err := m.queue.add("edit", title, actor, func(ctx context.Context, task *Task) (any, error) {
		release, err := m.waitIdle(ctx, task)
		if err != nil {
			return nil, err
		}
		defer release()
		backup, err := m.changeConfig(actor, configChange{
			ctx: ctx, task: task, action: "merge-models",
			detail: map[string]any{"canonical": req.Canonical, "aliases": req.Others},
			edit: func(current []byte) ([]byte, error) {
				if sha(current) != req.ConfigSHA {
					return nil, staleEdit
				}
				currentCfg, err := m.snapshot(current)
				if err != nil {
					return nil, err
				}
				currentPlan, err := m.planMerge(current, currentCfg, req)
				if err != nil || currentPlan.PlanSHA != req.PlanSHA {
					return nil, staleEdit
				}
				return currentPlan.raw, nil
			},
			check: func(candidate config.Config) error {
				if _, ok := candidate.Models[req.Canonical]; !ok {
					return staleEdit
				}
				for _, id := range req.Others {
					if _, ok := candidate.Models[id]; ok {
						return staleEdit
					}
				}
				return ctx.Err()
			},
			done: func(candidate config.Config) bool {
				for _, id := range req.Others {
					if _, ok := candidate.Models[id]; ok {
						return false
					}
				}
				for _, alias := range plan.Aliases {
					if alias != req.Canonical && !slices.Contains(candidate.Models[req.Canonical].Aliases, alias) {
						return false
					}
				}
				return true
			},
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"backup": backup, "canonical": req.Canonical, "aliases": plan.Aliases}, nil
	})
	if err != nil {
		writeQueueErr(w, task, err)
		return
	}
	m.audit(actor, "merge-models-queued", map[string]any{"canonical": req.Canonical, "aliases": req.Others})
	writeJSON(w, http.StatusAccepted, task)
}
