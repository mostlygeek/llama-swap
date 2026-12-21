package config

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var uuidRegexp = regexp.MustCompile(`^GPU-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const (
	defaultPlacementQueueTimeoutSeconds       = 120
	defaultPlacementLoadMaxAgeSeconds         = 5
	defaultPlacementMaxQueuedRequestsPerModel = 10
	placementBytesPerMiB                      = int64(1 << 20)
	maxPlacementContextTokens                 = math.MaxInt32
)

var (
	maxPlacementMiB             = int64(math.MaxInt64) / placementBytesPerMiB
	maxPlacementDurationSeconds = int64(math.MaxInt64) / int64(time.Second)
)

// PlacementConfig describes ordered GPU budgets for the placement capacity
// router. GPU identities are stable UUIDs rather than positional indices.
type PlacementConfig struct {
	GPUs                      []PlacementGPU `yaml:"gpus"`
	EvictionPolicy            string         `yaml:"evictionPolicy"`
	QueueTimeoutSeconds       int            `yaml:"queueTimeoutSeconds"`
	LoadMaxAgeSeconds         int            `yaml:"loadMaxAgeSeconds"`
	MaxQueuedRequestsPerModel int            `yaml:"maxQueuedRequestsPerModel"`
}

// PlacementGPU declares one GPU's effective memory budget in MiB.
type PlacementGPU struct {
	UUID                 string `yaml:"uuid"`
	CapacityMiB          int64  `yaml:"capacityMiB"`
	MarginMiB            int64  `yaml:"marginMiB"`
	ExternalMiB          int64  `yaml:"externalMiB"`
	CapacityExplicitZero bool   `yaml:"-" json:"-"`
	AutoCapacity         bool   `yaml:"-" json:"capacityAuto,omitempty"`
}

// ModelPlacement declares how a model may be placed on configured GPUs.
type ModelPlacement struct {
	Policy                   *ManualPlacementPolicy `yaml:"policy,omitempty"`
	SingleMiB                int64                  `yaml:"singleMiB"`
	SplitMiB                 map[string]int64       `yaml:"splitMiB,omitempty"`
	Protected                bool                   `yaml:"protected"`
	MaxReplicas              int                    `yaml:"maxReplicas,omitempty"`
	ReplicaMinSavingsSeconds int                    `yaml:"replicaMinSavingsSeconds,omitempty"`
	ReplicaQueueThreshold    int                    `yaml:"replicaQueueThreshold,omitempty"`
	ReplicaTTLSeconds        int                    `yaml:"replicaTTLSeconds,omitempty"`
	// MaxContextTokens caps authorized per-request context overrides; 0
	// disables them. The operator's GPU budgets must cover this context.
	MaxContextTokens int `yaml:"maxContextTokens,omitempty"`
}

// ManualPlacementPolicy is a persistent placement preference. GPU values are
// stable device UUIDs, never CUDA ordinals.
type ManualPlacementPolicy struct {
	Mode string   `yaml:"mode"`
	GPUs []string `yaml:"gpus,omitempty"`
}

// UnmarshalYAML accepts only known placement fields with integer values and
// applies defaults to omitted or zero queue timeout and load max age.
func (p *PlacementConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("capacity.placement must be a mapping")
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag != "!!str" {
			return fmt.Errorf("capacity.placement keys must be strings")
		}
		if _, duplicate := seen[key.Value]; duplicate {
			return fmt.Errorf("capacity.placement.%s is already defined", key.Value)
		}
		seen[key.Value] = struct{}{}
		switch key.Value {
		case "gpus":
			if value.Kind != yaml.SequenceNode {
				return fmt.Errorf("capacity.placement.gpus must be a sequence")
			}
			for index, gpu := range value.Content {
				if gpu.Kind != yaml.MappingNode {
					return fmt.Errorf("capacity.placement.gpus[%d] must be a mapping", index)
				}
			}
		case "queueTimeoutSeconds", "loadMaxAgeSeconds", "maxQueuedRequestsPerModel":
			if err := requirePlacementInteger(value, "capacity.placement."+key.Value); err != nil {
				return err
			}
		case "evictionPolicy":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" || (value.Value != "lru" && value.Value != "demand") {
				return fmt.Errorf("capacity.placement.evictionPolicy must be lru or demand")
			}
		default:
			return fmt.Errorf("unknown capacity placement setting %q", key.Value)
		}
	}

	type rawPlacementConfig PlacementConfig
	raw := rawPlacementConfig{
		EvictionPolicy:            "lru",
		QueueTimeoutSeconds:       defaultPlacementQueueTimeoutSeconds,
		LoadMaxAgeSeconds:         defaultPlacementLoadMaxAgeSeconds,
		MaxQueuedRequestsPerModel: defaultPlacementMaxQueuedRequestsPerModel,
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if raw.QueueTimeoutSeconds == 0 {
		raw.QueueTimeoutSeconds = defaultPlacementQueueTimeoutSeconds
	}
	if raw.EvictionPolicy == "" {
		raw.EvictionPolicy = "lru"
	}
	if raw.LoadMaxAgeSeconds == 0 {
		raw.LoadMaxAgeSeconds = defaultPlacementLoadMaxAgeSeconds
	}
	*p = PlacementConfig(raw)
	return nil
}

// UnmarshalYAML rejects unknown GPU fields, non-string UUIDs, and non-integer
// memory values before yaml.v3 can truncate fractional numbers.
func (g *PlacementGPU) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("GPU placement must be a mapping")
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	capacitySet := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag != "!!str" {
			return fmt.Errorf("GPU placement keys must be strings")
		}
		if _, duplicate := seen[key.Value]; duplicate {
			return fmt.Errorf("GPU placement setting %s is already defined", key.Value)
		}
		seen[key.Value] = struct{}{}
		switch key.Value {
		case "uuid":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
				return fmt.Errorf("GPU placement uuid must be a string")
			}
			if strings.TrimSpace(value.Value) == "" {
				return fmt.Errorf("GPU placement uuid must be a nonempty string")
			}
		case "capacityMiB", "marginMiB", "externalMiB":
			if err := requirePlacementInteger(value, "GPU placement "+key.Value); err != nil {
				return err
			}
			if key.Value == "capacityMiB" {
				capacitySet = true
			}
		default:
			return fmt.Errorf("unknown GPU placement setting %q", key.Value)
		}
	}
	type rawPlacementGPU PlacementGPU
	if err := node.Decode((*rawPlacementGPU)(g)); err != nil {
		return err
	}
	g.CapacityExplicitZero = capacitySet && g.CapacityMiB == 0
	return nil
}

// UnmarshalYAML rejects unknown model placement fields and non-integer memory
// values, and requires splitMiB entries to map string UUIDs to integers.
func (m *ModelPlacement) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("model placement must be a mapping")
	}
	seen := make(map[string]struct{}, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag != "!!str" {
			return fmt.Errorf("model placement keys must be strings")
		}
		if _, duplicate := seen[key.Value]; duplicate {
			return fmt.Errorf("model placement setting %s is already defined", key.Value)
		}
		seen[key.Value] = struct{}{}
		switch key.Value {
		case "singleMiB":
			if err := requirePlacementInteger(value, "model placement singleMiB"); err != nil {
				return err
			}
		case "maxReplicas":
			if err := requirePlacementInteger(value, "model placement maxReplicas"); err != nil {
				return err
			}
		case "replicaMinSavingsSeconds", "replicaQueueThreshold", "replicaTTLSeconds":
			if err := requirePlacementInteger(value, "model placement "+key.Value); err != nil {
				return err
			}
		case "maxContextTokens":
			if err := requirePlacementInteger(value, "model placement maxContextTokens"); err != nil {
				return err
			}
		case "policy":
			if value.Kind != yaml.MappingNode {
				return fmt.Errorf("model placement policy must be a mapping")
			}
			for j := 0; j+1 < len(value.Content); j += 2 {
				field, fieldValue := value.Content[j], value.Content[j+1]
				if field.Tag != "!!str" || (field.Value != "mode" && field.Value != "gpus") {
					return fmt.Errorf("unknown model placement policy field %q", field.Value)
				}
				if field.Value == "mode" && (fieldValue.Kind != yaml.ScalarNode || fieldValue.Tag != "!!str") {
					return fmt.Errorf("model placement policy.mode must be a string")
				}
				if field.Value == "gpus" {
					if fieldValue.Kind != yaml.SequenceNode {
						return fmt.Errorf("model placement policy.gpus must be a sequence")
					}
					for _, uuid := range fieldValue.Content {
						if uuid.Kind != yaml.ScalarNode || uuid.Tag != "!!str" {
							return fmt.Errorf("model placement policy.gpus entries must be strings")
						}
					}
				}
			}
		case "splitMiB":
			if value.Kind != yaml.MappingNode {
				return fmt.Errorf("model placement splitMiB must be a mapping")
			}
			splitSeen := make(map[string]struct{}, len(value.Content)/2)
			for j := 0; j+1 < len(value.Content); j += 2 {
				splitKey, splitValue := value.Content[j], value.Content[j+1]
				if splitKey.Tag != "!!str" || strings.TrimSpace(splitKey.Value) == "" {
					return fmt.Errorf("model placement splitMiB UUIDs must be nonempty strings")
				}
				if _, duplicate := splitSeen[splitKey.Value]; duplicate {
					return fmt.Errorf("model placement splitMiB.%s is already defined", splitKey.Value)
				}
				splitSeen[splitKey.Value] = struct{}{}
				if err := requirePlacementInteger(splitValue, "model placement splitMiB."+splitKey.Value); err != nil {
					return err
				}
			}
		case "protected":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" {
				return fmt.Errorf("model placement protected must be a boolean")
			}
		default:
			return fmt.Errorf("unknown model placement setting %q", key.Value)
		}
	}
	type rawModelPlacement ModelPlacement
	return node.Decode((*rawModelPlacement)(m))
}

func requirePlacementInteger(node *yaml.Node, path string) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!int" {
		return fmt.Errorf("%s must be an integer", path)
	}
	return nil
}

// validatePlacementBudget validates GPU identities and budgets and returns
// each GPU's usable MiB after external memory and margin.
func validatePlacementBudget(p *PlacementConfig) (map[string]int64, error) {
	if p == nil {
		return nil, fmt.Errorf("capacity.placement configuration is required")
	}
	if p.QueueTimeoutSeconds < 0 {
		return nil, fmt.Errorf("capacity.placement.queueTimeoutSeconds must be a nonnegative integer")
	}
	if p.MaxQueuedRequestsPerModel < 0 {
		return nil, fmt.Errorf("capacity.placement.maxQueuedRequestsPerModel must be a nonnegative integer")
	}
	if p.MaxQueuedRequestsPerModel > 10000 {
		return nil, fmt.Errorf("capacity.placement.maxQueuedRequestsPerModel must not exceed 10000")
	}
	if int64(p.QueueTimeoutSeconds) > maxPlacementDurationSeconds {
		return nil, fmt.Errorf("capacity.placement.queueTimeoutSeconds overflows time.Duration")
	}
	if p.LoadMaxAgeSeconds < 0 {
		return nil, fmt.Errorf("capacity.placement.loadMaxAgeSeconds must be a nonnegative integer")
	}
	if int64(p.LoadMaxAgeSeconds) > maxPlacementDurationSeconds {
		return nil, fmt.Errorf("capacity.placement.loadMaxAgeSeconds overflows time.Duration")
	}
	if len(p.GPUs) == 0 {
		return nil, fmt.Errorf("capacity.placement.gpus must contain at least one GPU")
	}

	budgets := make(map[string]int64, len(p.GPUs))
	for i, gpu := range p.GPUs {
		if strings.TrimSpace(gpu.UUID) == "" {
			return nil, fmt.Errorf("capacity.placement.gpus[%d].uuid must be a nonempty string", i)
		}
		if _, duplicate := budgets[gpu.UUID]; duplicate {
			return nil, fmt.Errorf("duplicate GPU uuid %q in capacity.placement.gpus", gpu.UUID)
		}
		if !uuidRegexp.MatchString(gpu.UUID) {
			return nil, fmt.Errorf("GPU uuid %q must match format GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx (lowercase hex)", gpu.UUID)
		}
		if gpu.CapacityMiB <= 0 {
			return nil, fmt.Errorf("GPU %q capacityMiB must be a positive integer after driver detection", gpu.UUID)
		}
		if gpu.CapacityMiB > maxPlacementMiB {
			return nil, fmt.Errorf("GPU %q capacityMiB overflows byte conversion", gpu.UUID)
		}
		if gpu.MarginMiB < 0 {
			return nil, fmt.Errorf("GPU %q marginMiB must be a nonnegative integer", gpu.UUID)
		}
		if gpu.MarginMiB > maxPlacementMiB {
			return nil, fmt.Errorf("GPU %q marginMiB overflows byte conversion", gpu.UUID)
		}
		if gpu.ExternalMiB < 0 {
			return nil, fmt.Errorf("GPU %q externalMiB must be a nonnegative integer", gpu.UUID)
		}
		if gpu.ExternalMiB > maxPlacementMiB {
			return nil, fmt.Errorf("GPU %q externalMiB overflows byte conversion", gpu.UUID)
		}
		overhead := gpu.MarginMiB + gpu.ExternalMiB
		if overhead >= gpu.CapacityMiB {
			return nil, fmt.Errorf("GPU %q has an invalid budget: marginMiB + externalMiB must be less than capacityMiB", gpu.UUID)
		}
		budgets[gpu.UUID] = gpu.CapacityMiB - overhead
	}
	return budgets, nil
}

func validatePlacementModels(budgets map[string]int64, models map[string]ModelConfig) error {
	ids := make([]string, 0, len(models))
	for id := range models {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	for _, id := range ids {
		model := models[id]
		if model.Placement == nil {
			return fmt.Errorf("model %q: placement is required when capacity placement is active", id)
		}
		if len(model.Capacities) > 0 || model.EvictCost != 0 {
			return fmt.Errorf("model %q: placement cannot be mixed with legacy capacities or evict_cost", id)
		}
		if err := validateModelPlacement(id, model.Placement, budgets); err != nil {
			return err
		}
		if err := validateModelPlacementUnloadAfter(id, int64(model.UnloadAfter)); err != nil {
			return err
		}
	}
	return nil
}

func validateModelPlacement(id string, p *ModelPlacement, budgets map[string]int64) error {
	if p.Policy != nil {
		policy := p.Policy
		seen := make(map[string]bool, len(policy.GPUs))
		for _, uuid := range policy.GPUs {
			if _, ok := budgets[uuid]; !ok || seen[uuid] {
				return fmt.Errorf("model %q: placement.policy references an unknown or duplicate GPU UUID %q", id, uuid)
			}
			seen[uuid] = true
		}
		switch policy.Mode {
		case "auto":
			if len(policy.GPUs) != 0 {
				return fmt.Errorf("model %q: auto placement.policy must not name GPUs", id)
			}
		case "prefer", "force":
			if len(policy.GPUs) != 1 {
				return fmt.Errorf("model %q: placement.policy %s requires exactly one GPU UUID", id, policy.Mode)
			}
			if p.SingleMiB <= 0 {
				return fmt.Errorf("model %q: placement.policy %s requires singleMiB", id, policy.Mode)
			}
		case "split":
			if len(policy.GPUs) < 2 {
				return fmt.Errorf("model %q: split placement.policy requires at least two GPU UUIDs", id)
			}
			selected := 0
			for _, uuid := range policy.GPUs {
				if p.SplitMiB[uuid] > 0 {
					selected++
				}
			}
			if selected != len(policy.GPUs) || selected != len(p.SplitMiB) {
				return fmt.Errorf("model %q: split placement.policy must match the complete splitMiB GPU set", id)
			}
		default:
			return fmt.Errorf("model %q: placement.policy.mode must be auto, prefer, force or split", id)
		}
	}
	if p.SingleMiB < 0 {
		return fmt.Errorf("model %q: placement.singleMiB must be a nonnegative integer", id)
	}
	if p.SingleMiB > maxPlacementMiB {
		return fmt.Errorf("model %q: placement.singleMiB overflows byte conversion", id)
	}
	if p.MaxReplicas < 0 || p.MaxReplicas > 2 {
		return fmt.Errorf("model %q: placement.maxReplicas must be 0, 1 or 2", id)
	}
	if p.ReplicaMinSavingsSeconds < 0 || int64(p.ReplicaMinSavingsSeconds) > maxPlacementDurationSeconds {
		return fmt.Errorf("model %q: placement.replicaMinSavingsSeconds must be nonnegative and fit in time.Duration", id)
	}
	if p.ReplicaQueueThreshold < 0 {
		return fmt.Errorf("model %q: placement.replicaQueueThreshold must be nonnegative", id)
	}
	if p.ReplicaTTLSeconds < 0 || int64(p.ReplicaTTLSeconds) > maxPlacementDurationSeconds {
		return fmt.Errorf("model %q: placement.replicaTTLSeconds must be nonnegative and fit in time.Duration", id)
	}
	if p.MaxReplicas < 2 && (p.ReplicaMinSavingsSeconds > 0 || p.ReplicaQueueThreshold > 0 || p.ReplicaTTLSeconds > 0) {
		return fmt.Errorf("model %q: replica policy settings require placement.maxReplicas: 2", id)
	}
	if p.MaxContextTokens < 0 || p.MaxContextTokens > maxPlacementContextTokens {
		return fmt.Errorf("model %q: placement.maxContextTokens must be between 0 and %d", id, maxPlacementContextTokens)
	}

	singleViable := false
	if p.SingleMiB > 0 {
		for _, budget := range budgets {
			if p.SingleMiB <= budget {
				singleViable = true
				break
			}
		}
	}
	if p.Policy != nil {
		switch p.Policy.Mode {
		case "force":
			singleViable = p.SingleMiB <= budgets[p.Policy.GPUs[0]]
		case "split":
			singleViable = false
		}
	}
	if p.MaxReplicas == 2 {
		if p.SingleMiB <= 0 {
			return fmt.Errorf("model %q: placement.maxReplicas 2 requires a positive singleMiB", id)
		}
		fittingGPUs := 0
		for _, budget := range budgets {
			if p.SingleMiB <= budget {
				fittingGPUs++
			}
		}
		if fittingGPUs < 2 {
			return fmt.Errorf("model %q: placement.maxReplicas 2 requires singleMiB to fit on at least 2 GPU budgets", id)
		}
	}

	splitViable := false
	if p.SplitMiB != nil {
		if len(p.SplitMiB) < 2 {
			return fmt.Errorf("model %q: placement.splitMiB must contain at least 2 GPU participants", id)
		}
		uuids := make([]string, 0, 2)
		for uuid := range p.SplitMiB {
			uuids = append(uuids, uuid)
		}
		sort.Strings(uuids)
		splitViable = true
		for _, uuid := range uuids {
			need := p.SplitMiB[uuid]
			if need <= 0 {
				return fmt.Errorf("model %q: placement.splitMiB.%s must be a positive integer", id, uuid)
			}
			if need > maxPlacementMiB {
				return fmt.Errorf("model %q: placement.splitMiB.%s overflows byte conversion", id, uuid)
			}
			if !uuidRegexp.MatchString(uuid) {
				return fmt.Errorf("model %q: placement.splitMiB key %q must match format GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx (lowercase hex)", id, uuid)
			}
			budget, found := budgets[uuid]
			if !found {
				return fmt.Errorf("model %q: placement.splitMiB references unknown GPU uuid %q", id, uuid)
			}
			if need > budget {
				splitViable = false
			}
		}
	}
	if p.Policy != nil && p.Policy.Mode == "force" {
		splitViable = false
	}

	if !singleViable && !splitViable {
		return fmt.Errorf("model %q: no viable plan for placement", id)
	}
	return nil
}

func validateModelPlacementUnloadAfter(id string, unloadAfter int64) error {
	if unloadAfter > maxPlacementDurationSeconds {
		return fmt.Errorf("model %q: ttl %d overflows time.Duration in placement mode (max %d seconds)", id, unloadAfter, maxPlacementDurationSeconds)
	}
	return nil
}
