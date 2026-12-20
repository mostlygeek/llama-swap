package modelmanager

// Placement fields of the model editor. They are offered only when the
// capacity placement router is active and the model's placement block is
// written literally in the main config file, and a change rewrites just that
// block so the rest of the file stays as written.

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

const placementPrefix = "placement."

// placementActive reports whether the loaded config routes through the
// capacity placement planner, the only mode where placement means anything.
func placementActive(cfg config.Config) bool {
	c := cfg.Routing.Router.Settings.Capacity
	return cfg.Routing.Router.Use == "capacity" && c != nil && c.Placement != nil
}

func samePlacement(a, b *config.ModelPlacement) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.SingleMiB == b.SingleMiB && a.MaxReplicas == b.MaxReplicas &&
		a.Protected == b.Protected && maps.Equal(a.SplitMiB, b.SplitMiB) && sameManualPolicy(a.Policy, b.Policy)
}

func sameManualPolicy(a, b *config.ManualPlacementPolicy) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Mode == b.Mode && slices.Equal(a.GPUs, b.GPUs)
}

// literalNode reports whether n is written out in full: no YAML anchor,
// alias or merge key that would hide or share entries with other nodes.
func literalNode(n *yaml.Node) bool {
	if n == nil || n.Kind == yaml.AliasNode || n.Anchor != "" {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Kind == yaml.ScalarNode && n.Content[i].Value == "<<" {
			return false
		}
	}
	for _, c := range n.Content {
		if !literalNode(c) {
			return false
		}
	}
	return true
}

// placementEditable reports whether the YAML node means exactly want without
// aliases or macro-expanded values, so the editor can rewrite it safely.
func placementEditable(n *yaml.Node, want *config.ModelPlacement) bool {
	if want == nil || n == nil || n.Kind != yaml.MappingNode || n.Style&yaml.FlowStyle != 0 || !literalNode(n) {
		return false
	}
	var got config.ModelPlacement
	if n.Decode(&got) != nil {
		return false
	}
	return samePlacement(&got, want)
}

// addPlacementFields adds the placement values and choices to the form of a
// model whose placement can be edited.
func addPlacementFields(f *editForm, id string, n *yaml.Node, cfg config.Config) {
	p := cfg.Models[id].Placement
	if !placementActive(cfg) || !placementEditable(child(n, "placement"), p) {
		return
	}
	f.Values[placementPrefix+"singleMiB"] = strconv.FormatInt(p.SingleMiB, 10)
	f.Values[placementPrefix+"maxReplicas"] = strconv.Itoa(p.MaxReplicas)
	f.Values[placementPrefix+"protected"] = strconv.FormatBool(p.Protected)
	policyMode := "auto"
	var policyGPUs []string
	if p.Policy != nil {
		policyMode = p.Policy.Mode
		policyGPUs = p.Policy.GPUs
	}
	f.Values[placementPrefix+"policy.mode"] = policyMode
	f.Values[placementPrefix+"policy.gpus"] = strings.Join(policyGPUs, ",")
	f.Choices[placementPrefix+"maxReplicas"] = []string{"0", "1", "2"}
	f.Choices[placementPrefix+"protected"] = []string{"false", "true"}
	f.Choices[placementPrefix+"policy.mode"] = []string{"auto", "prefer", "force", "split"}
	for _, gpu := range cfg.Routing.Router.Settings.Capacity.Placement.GPUs {
		f.Values[placementPrefix+"splitMiB."+gpu.UUID] = strconv.FormatInt(p.SplitMiB[gpu.UUID], 10)
	}
}

// placementAmount parses a canonical nonnegative decimal integer, so values
// like "01", "+1" or "1.5" are refused instead of being reinterpreted.
func placementAmount(value string) (int64, bool) {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != value {
		return 0, false
	}
	return n, true
}

// gpuBudget returns the usable MiB of a configured GPU.
func gpuBudget(cfg config.Config, uuid string) (int64, bool) {
	c := cfg.Routing.Router.Settings.Capacity
	if c == nil || c.Placement == nil {
		return 0, false
	}
	for _, gpu := range c.Placement.GPUs {
		if gpu.UUID == uuid {
			return gpu.CapacityMiB - gpu.MarginMiB - gpu.ExternalMiB, true
		}
	}
	return 0, false
}

// placementChange validates one placement field value.
func placementChange(cfg config.Config, key, value string) error {
	rest := strings.TrimPrefix(key, placementPrefix)
	amount := func(name string) (int64, error) {
		n, ok := placementAmount(value)
		if !ok {
			return 0, fmt.Errorf("%s must be a nonnegative whole number of MiB (0 disables it)", name)
		}
		return n, nil
	}
	switch {
	case rest == "singleMiB":
		_, err := amount("placement.singleMiB")
		return err
	case rest == "maxReplicas":
		if !slices.Contains([]string{"0", "1", "2"}, value) {
			return errors.New("placement.maxReplicas must be 0, 1 or 2")
		}
	case rest == "protected":
		if value != "false" && value != "true" {
			return errors.New("placement.protected must be false or true")
		}
	case rest == "policy.mode":
		if !slices.Contains([]string{"auto", "prefer", "force", "split"}, value) {
			return errors.New("placement.policy.mode must be auto, prefer, force or split")
		}
	case rest == "policy.gpus":
		if value == "" {
			return nil
		}
		seen := map[string]bool{}
		for _, uuid := range strings.Split(value, ",") {
			if _, ok := gpuBudget(cfg, uuid); !ok || seen[uuid] {
				return fmt.Errorf("placement.policy.gpus contains an unknown or duplicate GPU UUID %q", uuid)
			}
			seen[uuid] = true
		}
	case strings.HasPrefix(rest, "splitMiB."):
		uuid := strings.TrimPrefix(rest, "splitMiB.")
		need, err := amount("placement.splitMiB." + uuid)
		if err != nil {
			return err
		}
		budget, ok := gpuBudget(cfg, uuid)
		if !ok {
			return fmt.Errorf("placement.splitMiB.%s: GPU is not configured", uuid)
		}
		if need > budget {
			return fmt.Errorf("placement.splitMiB.%s exceeds the GPU budget (%d MiB)", uuid, budget)
		}
	default:
		return errUnsafeEdit
	}
	return nil
}

// editPlacement rewrites the placement block of model id in raw, keeping
// every other line. changes holds only keys the edit form offered.
func editPlacement(raw []byte, id string, cfg config.Config, changes map[string]string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 {
		return nil, errUnsafeEdit
	}
	root := doc.Content[0]
	models := child(root, "models")
	if models == nil || models.Kind != yaml.MappingNode || models.Style&yaml.FlowStyle != 0 {
		return nil, errUnsafeEdit
	}
	index := -1
	for i := 0; i+1 < len(models.Content); i += 2 {
		if models.Content[i].Value == id {
			index = i
		}
	}
	if index < 0 || models.Content[index+1].Kind != yaml.MappingNode {
		return nil, errUnsafeEdit
	}
	model := models.Content[index+1]
	ki := -1
	for i := 0; i+1 < len(model.Content); i += 2 {
		if model.Content[i].Value == "placement" {
			ki = i
		}
	}
	if ki < 0 || !placementEditable(model.Content[ki+1], cfg.Models[id].Placement) {
		return nil, errUnsafeEdit
	}
	key, node := model.Content[ki], model.Content[ki+1]

	setScalar := func(n *yaml.Node, tag, value string) {
		n.Kind, n.Tag, n.Value, n.Style = yaml.ScalarNode, tag, value, 0
		n.Anchor, n.Alias, n.Content = "", nil, nil
	}
	set := func(name, tag, value string) {
		if c := child(node, name); c != nil {
			setScalar(c, tag, value)
			return
		}
		node.Content = append(node.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value})
	}
	drop := func(parent *yaml.Node, name string) {
		for i := 0; i+1 < len(parent.Content); i += 2 {
			if parent.Content[i].Value == name {
				parent.Content = slices.Delete(parent.Content, i, i+2)
				return
			}
		}
	}

	for _, field := range []struct{ key, tag string }{
		{"singleMiB", "!!int"}, {"maxReplicas", "!!int"}, {"protected", "!!bool"},
	} {
		value, ok := changes[placementPrefix+field.key]
		if !ok {
			continue
		}
		if value == "0" || value == "false" {
			drop(node, field.key)
			continue
		}
		set(field.key, field.tag, value)
	}
	if replicas, changed := changes[placementPrefix+"maxReplicas"]; changed && replicas != "2" {
		for _, name := range []string{"replicaTTLSeconds", "replicaMinSavingsSeconds", "replicaQueueThreshold"} {
			drop(node, name)
		}
	}
	mode, modeSet := changes[placementPrefix+"policy.mode"]
	newGPUs, gpuListSet := changes[placementPrefix+"policy.gpus"]
	if modeSet || gpuListSet {
		policyNode := child(node, "policy")
		if !modeSet {
			mode = "auto"
			if oldMode := child(policyNode, "mode"); oldMode != nil {
				mode = oldMode.Value
			}
		}
		gpus := []string(nil)
		if mode == "auto" {
			gpus = nil
		} else if gpuListSet {
			if newGPUs != "" {
				gpus = strings.Split(newGPUs, ",")
			}
		} else if policyNode != nil {
			if oldGPUs := child(policyNode, "gpus"); oldGPUs != nil {
				_ = oldGPUs.Decode(&gpus)
			}
		}
		validCount := (mode == "auto" && len(gpus) == 0) || ((mode == "prefer" || mode == "force") && len(gpus) == 1) || (mode == "split" && len(gpus) >= 2)
		if !validCount {
			return nil, fmt.Errorf("placement.policy %s has an invalid GPU set", mode)
		}
		policy := policyNode
		if policy == nil {
			policy = &yaml.Node{Kind: yaml.MappingNode}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "policy"}, policy)
		}
		modeNode := child(policy, "mode")
		if modeNode == nil {
			policy.Content = append(policy.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "mode"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: mode})
		} else {
			setScalar(modeNode, "!!str", mode)
		}
		gpuNode := child(policy, "gpus")
		if len(gpus) == 0 {
			if gpuNode != nil {
				drop(policy, "gpus")
			}
		} else {
			seq := &yaml.Node{Kind: yaml.SequenceNode}
			for _, uuid := range gpus {
				seq.Content = append(seq.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: uuid})
			}
			if gpuNode == nil {
				policy.Content = append(policy.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "gpus"}, seq)
			} else {
				for i := range policy.Content {
					if policy.Content[i] == gpuNode {
						policy.Content[i] = seq
					}
				}
			}
		}
	}
	var uuids []string
	for k := range changes {
		if uuid, ok := strings.CutPrefix(k, placementPrefix+"splitMiB."); ok {
			uuids = append(uuids, uuid)
		}
	}
	slices.Sort(uuids)
	for _, uuid := range uuids {
		value := changes[placementPrefix+"splitMiB."+uuid]
		split := child(node, "splitMiB")
		if value == "0" {
			if split != nil {
				drop(split, uuid)
				if len(split.Content) == 0 {
					drop(node, "splitMiB")
				}
			}
			continue
		}
		if split == nil {
			split = &yaml.Node{Kind: yaml.MappingNode}
			node.Content = append(node.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "splitMiB"}, split)
		}
		if c := child(split, uuid); c != nil {
			setScalar(c, "!!int", value)
		} else {
			split.Content = append(split.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: uuid},
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: value})
		}
	}

	var want config.ModelPlacement
	if err := node.Decode(&want); err != nil {
		return nil, errUnsafeEdit
	}

	wrapper := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "placement", LineComment: key.LineComment},
		node,
	}}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(wrapper); err != nil {
		return nil, errUnsafeEdit
	}
	if err := enc.Close(); err != nil {
		return nil, errUnsafeEdit
	}
	indent := strings.Repeat(" ", key.Column-1)
	var block strings.Builder
	for _, line := range strings.SplitAfter(buf.String(), "\n") {
		if line == "" {
			continue
		}
		if line == "\n" {
			block.WriteString(line)
			continue
		}
		block.WriteString(indent)
		block.WriteString(line)
	}

	lines := strings.SplitAfter(string(raw), "\n")
	ranges := topRanges(root, lines)
	modelRange, ok := ranges["models"]
	if !ok {
		return nil, errUnsafeEdit
	}
	end := modelRange[1]
	if index+2 < len(models.Content) {
		end = keyStart(lines, models.Content[index+2].Line)
	}
	if ki+2 < len(model.Content) {
		end = keyStart(lines, model.Content[ki+2].Line)
	}
	for end-1 > key.Line && strings.TrimSpace(lines[end-2]) == "" {
		end--
	}
	start := key.Line
	if start < 1 || end <= start || end > len(lines)+1 {
		return nil, errUnsafeEdit
	}
	// Nothing but the placement block's own lines may fall in the range.
	for l := start + 1; l < end; l++ {
		text := lines[l-1]
		if strings.TrimSpace(text) == "" || strings.HasPrefix(strings.TrimSpace(text), "#") {
			continue
		}
		if len(text)-len(strings.TrimLeft(text, " ")) <= key.Column-1 {
			return nil, errUnsafeEdit
		}
	}

	var out strings.Builder
	for i := 1; i <= len(lines); i++ {
		if i == start {
			out.WriteString(block.String())
			continue
		}
		if i < start || i >= end {
			out.WriteString(lines[i-1])
		}
	}
	edited := []byte(out.String())

	var check yaml.Node
	if err := yaml.Unmarshal(edited, &check); err != nil || len(check.Content) != 1 {
		return nil, errUnsafeEdit
	}
	saved := child(child(child(check.Content[0], "models"), id), "placement")
	var got config.ModelPlacement
	if saved == nil || saved.Decode(&got) != nil || !samePlacement(&got, &want) {
		return nil, errUnsafeEdit
	}
	return edited, nil
}
