package modelmanager

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

func fitSelectorAvailability(cfg config.Config) (bool, string) {
	if cfg.Routing.Router.Use != "capacity" {
		use := cfg.Routing.Router.Use
		if use == "" {
			use = "group"
		}
		return false, fmt.Sprintf("GPU sets require router capacity (currently %s)", use)
	}
	return true, ""
}

func normalizedGPUUUID(value string) string { return strings.ToLower(strings.TrimSpace(value)) }

type gpuSetStatus struct {
	ID      string          `json:"id"`
	Targets []string        `json:"targets"`
	Copies  []gpuCopyStatus `json:"copies"`
}
type gpuCopyStatus struct {
	ID     string `json:"id"`
	UUID   string `json:"uuid"`
	GPU    string `json:"gpu,omitempty"`
	Loaded bool   `json:"loaded"`
	Fits   bool   `json:"fits"`
}

func gpuSetsStatus(cfg config.Config, running []string, devices []detectedGPU) ([]gpuSetStatus, map[string]bool) {
	byUUID := map[string]detectedGPU{}
	for _, gpu := range devices {
		byUUID[normalizedGPUUUID(gpu.UUID)] = gpu
	}
	loaded := map[string]bool{}
	for _, id := range running {
		loaded[id] = true
	}
	var sets []gpuSetStatus
	children := map[string]bool{}
	for id, selector := range cfg.Selectors {
		if selector.Strategy != config.SelectorStrategyFit || len(selector.Targets) == 0 {
			continue
		}
		set := gpuSetStatus{ID: id, Targets: slices.Clone(selector.Targets)}
		valid := true
		for _, target := range selector.Targets {
			model, ok := cfg.Models[target]
			if !ok {
				valid = false
				break
			}
			uuid := ""
			for _, entry := range model.Env {
				key, value, ok := strings.Cut(entry, "=")
				if ok && key == "CUDA_VISIBLE_DEVICES" {
					uuid = value
				}
			}
			if uuid == "" {
				valid = false
				break
			}
			copy := gpuCopyStatus{ID: target, UUID: uuid, Loaded: loaded[target]}
			if gpu, ok := byUUID[normalizedGPUUUID(uuid)]; ok {
				copy.GPU = fmt.Sprintf("GPU %d · %s", gpu.Index, gpu.Name)
				copy.Fits = false
				if len(model.Capacities) == 1 {
					for pool, usage := range model.Capacities {
						scale, err := capacityPoolScale(cfg, pool, uuid, devices)
						if err == nil {
							copy.Fits = usage*scale <= gpu.VRAMMiB && usage <= cfg.Routing.Router.Settings.Capacity.Pools[pool]
						}
					}
				}
			}
			set.Copies = append(set.Copies, copy)
		}
		if valid {
			sets = append(sets, set)
			for _, target := range selector.Targets {
				children[target] = true
			}
		}
	}
	slices.SortFunc(sets, func(a, b gpuSetStatus) int { return strings.Compare(a.ID, b.ID) })
	return sets, children
}

func gpuTargetIDs(models []GPUModelPlan) []string {
	ids := make([]string, len(models))
	for i, model := range models {
		ids[i] = model.ID
	}
	return ids
}

func (m *Manager) planGPUModels(cfg config.Config, req RegisterRequest, model string, ctx int, kv string, projectorBytes int64, cmd string) ([]GPUModelPlan, error) {
	if req.GPU == "auto" {
		if ok, reason := fitSelectorAvailability(cfg); !ok {
			return nil, fmt.Errorf("automatic GPU registration unavailable: %s", reason)
		}
	}
	devices := m.detected().GPUs
	slices.SortFunc(devices, func(a, b detectedGPU) int { return a.Index - b.Index })
	if len(devices) == 0 {
		return nil, fmt.Errorf("no GPUs with stable UUIDs were detected")
	}
	if req.GPU != "auto" {
		found := false
		for _, device := range devices {
			if normalizedGPUUUID(device.UUID) == normalizedGPUUUID(req.GPU) {
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("GPU %q is not detected", req.GPU)
		}
		devices = slices.DeleteFunc(devices, func(device detectedGPU) bool { return normalizedGPUUUID(device.UUID) != normalizedGPUUUID(req.GPU) })
	}
	capacityRouter := cfg.Routing.Router.Use == "capacity" && cfg.Routing.Router.Settings.Capacity != nil && len(cfg.Routing.Router.Settings.Capacity.Pools) > 0
	if req.GPU == "auto" && !capacityRouter {
		return nil, fmt.Errorf("capacity router has no resource pools")
	}
	parts, _, err := localHeaders(model)
	if err != nil {
		return nil, fmt.Errorf("cannot estimate model for GPU registration: %w", err)
	}
	e, err := estimate(parts, projectorBytes, ctx, kv, 0, 0, cmd)
	if err != nil {
		return nil, err
	}
	usage := toMiB(e.VRAMGiB)
	sourcePool, sourceScale := "", int64(1)
	if existing, ok := cfg.Models[req.Name]; ok && len(existing.Capacities) == 1 {
		for pool := range existing.Capacities {
			sourcePool = pool
		}
		oldUUID := modelGPUUUID(existing)
		if oldUUID == "" {
			return nil, fmt.Errorf("cannot infer units for measured pool %q: model %q has no assigned GPU UUID", sourcePool, req.Name)
		}
		sourceScale, err = capacityPoolScale(cfg, sourcePool, oldUUID, m.detected().GPUs)
		if err != nil {
			return nil, err
		}
	}
	out := make([]GPUModelPlan, 0, len(devices))
	for i, device := range devices {
		id := req.Name
		if req.GPU == "auto" {
			id = fmt.Sprintf("%s-g%d", req.Name, i)
		}
		if _, exists := cfg.Models[id]; exists {
			return nil, fmt.Errorf("generated model name %q already exists", id)
		}
		if real, found := cfg.RealModelName(id); found {
			return nil, fmt.Errorf("generated model name %q is already an alias of %q", id, real)
		}
		if _, found := cfg.Selectors[id]; found {
			return nil, fmt.Errorf("generated model name %q is already a selector", id)
		}
		pool := strings.TrimSpace(req.GPUPools[device.UUID])
		if pool == "" {
			pool = inferPoolForGPU(cfg, device.UUID)
		}
		if pool == "" && req.GPU == "auto" {
			return nil, fmt.Errorf("choose a capacity pool for GPU %d (%s)", device.Index, device.UUID)
		}
		if pool != "" && (!capacityRouter || cfg.Routing.Router.Settings.Capacity.Pools[pool] == 0) {
			return nil, fmt.Errorf("pool %q is not configured in routing.router.settings.capacity.pools", pool)
		}
		capacity := usage
		poolScale := int64(1)
		if pool != "" {
			poolScale, err = capacityPoolScale(cfg, pool, device.UUID, m.detected().GPUs)
			if err != nil {
				return nil, err
			}
		}
		if cfgModel, exists := cfg.Models[req.Name]; exists {
			if len(cfgModel.Capacities) > 1 {
				return nil, fmt.Errorf("cannot convert %q: capacities span multiple pools; consolidate to one pool first", req.Name)
			}
			if measured, exists := cfgModel.Capacities[pool]; exists {
				capacity = measured * poolScale
			} else if len(cfgModel.Capacities) == 1 {
				oldPool := ""
				for name := range cfgModel.Capacities {
					oldPool = name
				}
				oldScale, scaleErr := capacityPoolScale(cfg, oldPool, modelGPUUUID(cfgModel), m.detected().GPUs)
				if scaleErr != nil {
					return nil, scaleErr
				}
				capacity = cfgModel.Capacities[oldPool] * oldScale
			}
		}
		if pool != "" {
			if err := validateGPUCapacityFits(id, device.UUID, pool, capacity, device.VRAMMiB, cfg.Routing.Router.Settings.Capacity.Pools[pool], poolScale); err != nil {
				return nil, err
			}
		} else if err := validateGPUCapacityFits(id, device.UUID, "(unpooled)", capacity, device.VRAMMiB, capacity, 1); err != nil {
			return nil, err
		}
		out = append(out, GPUModelPlan{ID: id, UUID: device.UUID, Pool: pool, CapacityMiB: capacity, Fits: capacity <= device.VRAMMiB, PoolScale: poolScale, SourcePool: sourcePool, SourcePoolScale: sourceScale})
	}
	return out, nil
}

func inferPoolForGPU(cfg config.Config, uuid string) string {
	var found string
	for _, model := range cfg.Models {
		assigned := ""
		for _, entry := range model.Env {
			key, value, ok := strings.Cut(entry, "=")
			if ok && key == "CUDA_VISIBLE_DEVICES" {
				assigned = value
			}
		}
		if normalizedGPUUUID(assigned) != normalizedGPUUUID(uuid) || len(model.Capacities) != 1 {
			continue
		}
		for pool := range model.Capacities {
			if found != "" && found != pool {
				return ""
			}
			found = pool
		}
	}
	return found
}

func insertFitSelector(raw []byte, id string, targets []string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, fmt.Errorf("cannot parse config for selector")
	}
	root := doc.Content[0]
	selectors := child(root, "selectors")
	if selectors != nil {
		if selectors.Kind != yaml.MappingNode || selectors.Style&yaml.FlowStyle != 0 {
			return nil, fmt.Errorf("selectors must be a block mapping")
		}
		if child(selectors, id) != nil {
			return nil, fmt.Errorf("name %q is already used by a selector", id)
		}
	}
	models := child(root, "models")
	if models != nil && child(models, id) != nil {
		return nil, fmt.Errorf("name %q is already used by a model", id)
	}
	var out bytes.Buffer
	if selectors == nil {
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			raw = append(raw, '\n')
		}
		out.Write(raw)
		out.WriteString("\nselectors:\n")
	} else {
		lines := strings.SplitAfter(string(raw), "\n")
		end := len(lines) + 1
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "selectors" && i+2 < len(root.Content) {
				end = keyStart(lines, root.Content[i+2].Line)
			}
		}
		for line := 1; line < end; line++ {
			out.WriteString(lines[line-1])
		}
		if end > 1 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("fit selector needs targets")
	}
	fmt.Fprintf(&out, "  %s:\n    strategy: fit\n    targets:\n", quote(id))
	for _, target := range targets {
		fmt.Fprintf(&out, "      - %s\n", quote(target))
	}
	if selectors != nil {
		lines := strings.SplitAfter(string(raw), "\n")
		end := len(lines) + 1
		for i := 0; i+1 < len(root.Content); i += 2 {
			if root.Content[i].Value == "selectors" && i+2 < len(root.Content) {
				end = keyStart(lines, root.Content[i+2].Line)
			}
		}
		for line := end; line <= len(lines); line++ {
			out.WriteString(lines[line-1])
		}
	}
	result := out.Bytes()
	var before, after map[string]any
	if err := yaml.Unmarshal(raw, &before); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(result, &after); err != nil {
		return nil, err
	}
	if before["selectors"] == nil {
		before["selectors"] = map[string]any{}
	}
	before["selectors"].(map[string]any)[id] = map[string]any{"strategy": "fit", "targets": stringSliceAny(targets)}
	if !reflect.DeepEqual(before, after) {
		return nil, fmt.Errorf("adding fit selector changes other config values")
	}
	return result, nil
}

func stringSliceAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func convertModelToGPUSet(raw []byte, cfg config.Config, id string, copies []GPUModelPlan) ([]byte, error) {
	if len(copies) < 1 {
		return nil, fmt.Errorf("automatic conversion needs a GPU")
	}
	model, ok := cfg.Models[id]
	if !ok {
		return nil, fmt.Errorf("model %q does not exist", id)
	}
	if _, exists := cfg.Selectors[id]; exists {
		return nil, fmt.Errorf("%q is already a selector", id)
	}
	if len(model.Capacities) > 1 {
		return nil, fmt.Errorf("cannot convert %q: capacities span multiple pools; consolidate to one pool first", id)
	}
	for _, copy := range copies {
		if copy.Pool == "" || copy.CapacityMiB <= 0 {
			return nil, fmt.Errorf("every GPU copy needs an explicit pool and estimated capacity")
		}
	}
	scales := map[string]int64{}
	for _, copy := range copies {
		scale := copy.PoolScale
		if scale == 0 {
			scale = 1
		}
		if old, ok := scales[copy.Pool]; ok && old != scale {
			return nil, fmt.Errorf("pool %q maps to GPUs with different capacity units", copy.Pool)
		}
		scales[copy.Pool] = scale
		if copy.SourcePool != "" {
			if prior, ok := scales[copy.SourcePool]; ok && prior != copy.SourcePoolScale {
				return nil, fmt.Errorf("pool %q has conflicting capacity units", copy.SourcePool)
			}
			scales[copy.SourcePool] = copy.SourcePoolScale
		}
	}
	var err error
	raw, err = normalizeGPUCapacityPools(raw, cfg, scales)
	if err != nil {
		return nil, err
	}
	next, err := renameCloneModelAndGroups(raw, id, gpuTargetIDs(copies))
	if err != nil {
		return nil, err
	}
	changes := routingRequest{Models: map[string]map[string]int64{}, fields: map[string]map[string]string{}, replaceCaps: map[string]bool{}}
	for _, copy := range copies {
		changes.Models[copy.ID] = map[string]int64{copy.Pool: copy.CapacityMiB, "evictCost": model.EvictCost}
		changes.fields[copy.ID] = map[string]string{"aliases": "", "unlisted": "true"}
		changes.replaceCaps[copy.ID] = true
	}
	next, err = setRouting(next, changes)
	if err != nil {
		return nil, err
	}
	for _, copy := range copies {
		next, err = replaceModelGPUEnv(next, copy.ID, copy.UUID)
		if err != nil {
			return nil, err
		}
	}
	next, err = insertFitSelector(next, id, gpuTargetIDs(copies))
	if err != nil {
		return nil, err
	}
	for _, alias := range model.Aliases {
		next, err = insertFitSelector(next, alias, gpuTargetIDs(copies))
		if err != nil {
			return nil, fmt.Errorf("cannot transfer alias %q: %w", alias, err)
		}
	}
	return next, nil
}

func convertGPUSetToFixed(raw []byte, cfg config.Config, id string) ([]byte, error) {
	selector, ok := cfg.Selectors[id]
	if !ok || selector.Strategy != config.SelectorStrategyFit || len(selector.Targets) < 1 {
		return nil, fmt.Errorf("%q is not an automatic GPU set", id)
	}
	for _, target := range selector.Targets {
		if _, ok := cfg.Models[target]; !ok {
			return nil, fmt.Errorf("selector target %q is missing", target)
		}
	}
	var names []string
	for name, candidate := range cfg.Selectors {
		if candidate.Strategy == config.SelectorStrategyFit && slices.Equal(candidate.Targets, selector.Targets) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	aliases := make([]string, 0, len(names))
	for _, name := range names {
		if name != id {
			aliases = append(aliases, name)
		}
	}
	first := selector.Targets[0]
	next, err := renameCloneModelAndGroups(raw, first, []string{id})
	if err != nil {
		return nil, err
	}
	next, err = removeSelectors(next, names)
	if err != nil {
		return nil, err
	}
	next, err = removeModels(next, selector.Targets[1:])
	if err != nil {
		return nil, err
	}
	fields := map[string]map[string]string{}
	if len(aliases) > 0 {
		values := make([]string, len(aliases))
		for i, alias := range aliases {
			values[i] = quote(alias)
		}
		fields[id] = map[string]string{"aliases": "[" + strings.Join(values, ", ") + "]", "unlisted": ""}
	} else {
		fields[id] = map[string]string{"aliases": "", "unlisted": ""}
	}
	return setRouting(next, routingRequest{fields: fields})
}

func removeSelectors(raw []byte, names []string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, fmt.Errorf("cannot parse selectors")
	}
	root := doc.Content[0]
	selectors := child(root, "selectors")
	if selectors == nil {
		return raw, nil
	}
	if selectors.Kind != yaml.MappingNode || selectors.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("selectors must be a block mapping")
	}
	lines := strings.SplitAfter(string(raw), "\n")
	drop := make([]bool, len(lines)+2)
	end := len(lines) + 1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "selectors" && i+2 < len(root.Content) {
			end = keyStart(lines, root.Content[i+2].Line)
		}
	}
	for i := 0; i+1 < len(selectors.Content); i += 2 {
		key := selectors.Content[i]
		if !slices.Contains(names, key.Value) {
			continue
		}
		to := end
		if i+2 < len(selectors.Content) {
			to = keyStart(lines, selectors.Content[i+2].Line)
		}
		from := keyStart(lines, key.Line)
		for line := from; line < to; line++ {
			drop[line] = true
		}
	}
	var out strings.Builder
	for i, line := range lines {
		if !drop[i+1] {
			out.WriteString(line)
		}
	}
	result := []byte(out.String())
	var before, after map[string]any
	if err := yaml.Unmarshal(raw, &before); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(result, &after); err != nil {
		return nil, err
	}
	if selectors, ok := before["selectors"].(map[string]any); ok {
		for _, name := range names {
			delete(selectors, name)
		}
		if len(selectors) == 0 {
			before["selectors"] = nil
		}
	}
	if !reflect.DeepEqual(before, after) {
		return nil, fmt.Errorf("removing selectors would alter unrelated YAML")
	}
	return result, nil
}

func renameCloneModelAndGroups(raw []byte, from string, ids []string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, fmt.Errorf("cannot parse main configuration")
	}
	root := doc.Content[0]
	models := child(root, "models")
	if models == nil || models.Kind != yaml.MappingNode || models.Style&yaml.FlowStyle != 0 {
		return nil, fmt.Errorf("models must be a block mapping")
	}
	for _, id := range ids {
		if child(models, id) != nil {
			return nil, fmt.Errorf("generated model %q already exists", id)
		}
	}
	idx := -1
	for i := 0; i+1 < len(models.Content); i += 2 {
		if models.Content[i].Value == from {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("model %q is not in the main configuration", from)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	key := models.Content[idx]
	start := keyStart(lines, key.Line)
	end := topRanges(root, lines)["models"][1]
	if idx+2 < len(models.Content) {
		end = keyStart(lines, models.Content[idx+2].Line)
	}
	block := append([]string(nil), lines[start-1:end-1]...)
	keyOffset := key.Line - start
	if keyOffset < 0 || keyOffset >= len(block) {
		return nil, fmt.Errorf("invalid model block")
	}
	_, rest, ok := strings.Cut(strings.TrimSuffix(block[keyOffset], "\n"), ":")
	if !ok {
		return nil, fmt.Errorf("unsupported model key line")
	}
	indent := block[keyOffset][:len(block[keyOffset])-len(strings.TrimLeft(block[keyOffset], " "))]
	inserted := make([]string, 0, len(block)*len(ids))
	for _, id := range ids {
		clone := append([]string(nil), block...)
		clone[keyOffset] = indent + quote(id) + ":" + rest + "\n"
		inserted = append(inserted, clone...)
	}
	groupInsert := map[int][]string{}
	groupDrop := map[int]bool{}
	if groups := groupsNode(root); groups != nil {
		for i := 1; i < len(groups.Content); i += 2 {
			members := child(groups.Content[i], "members")
			if members == nil {
				continue
			}
			for _, item := range members.Content {
				if item.Value != from {
					continue
				}
				if members.Style&yaml.FlowStyle != 0 {
					return nil, fmt.Errorf("group %s has flow-style members", groups.Content[i-1].Value)
				}
				line := lines[item.Line-1]
				prefix := line[:len(line)-len(strings.TrimLeft(line, " "))]
				comment := item.LineComment
				for n, id := range ids {
					suffix := ""
					if n == 0 {
						suffix = comment
					}
					groupInsert[item.Line] = append(groupInsert[item.Line], prefix+"- "+quote(id)+suffix+"\n")
				}
				groupDrop[item.Line] = true
			}
		}
	}
	var out strings.Builder
	for line := 1; line <= len(lines); line++ {
		if line == start {
			for _, part := range inserted {
				out.WriteString(part)
			}
		}
		for _, part := range groupInsert[line] {
			out.WriteString(part)
		}
		if line >= start && line < end {
			continue
		}
		if groupDrop[line] {
			continue
		}
		out.WriteString(lines[line-1])
	}
	result := []byte(out.String())
	var before, after map[string]any
	if err := yaml.Unmarshal(raw, &before); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(result, &after); err != nil {
		return nil, err
	}
	ms := before["models"].(map[string]any)
	value := ms[from]
	delete(ms, from)
	for _, id := range ids {
		ms[id] = value
	}
	if gs := groupMap(before); gs != nil {
		for _, rawGroup := range gs {
			g, ok := rawGroup.(map[string]any)
			if !ok {
				continue
			}
			members, ok := g["members"].([]any)
			if !ok {
				continue
			}
			next := make([]any, 0, len(members)+len(ids))
			for _, member := range members {
				if member == from {
					for _, id := range ids {
						next = append(next, id)
					}
				} else {
					next = append(next, member)
				}
			}
			g["members"] = next
		}
	}
	if !reflect.DeepEqual(before, after) {
		return nil, fmt.Errorf("renaming the model changes unrelated YAML")
	}
	return result, nil
}
