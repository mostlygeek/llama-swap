package config

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hw"
	"gopkg.in/yaml.v3"
)

var placementDriverQuery = hw.QueryNvidiaPlacement

// LoadConfigFromReader expands macros, applies defaults, and validates the
// configuration, normalizing legacy and selected router settings.
func LoadConfigFromReader(r io.Reader) (Config, error) {
	return loadConfigFromReader(r, true, nil)
}

func loadConfigFromReader(r io.Reader, resolveAutomaticPlacement bool, fallback *PlacementConfig) (Config, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Config{}, err
	}
	yamlStr := string(data)

	// Phase 1: Substitute all ${env.VAR} macros at string level
	// This is safe because env values are simple strings without YAML formatting
	yamlStr, err = substituteEnvMacros(yamlStr)
	if err != nil {
		return Config{}, err
	}

	raw, macroConfig, err := resolveConfigMacros(yamlStr)
	if err != nil {
		return Config{}, err
	}
	delete(raw, "defs")

	resolvedYAML, err := yaml.Marshal(raw)
	if err != nil {
		return Config{}, err
	}

	// Decode the resolved values into the full Config with defaults.
	config := Config{
		HealthCheckTimeout: 120,
		StartPort:          5800,
		LogLevel:           "info",
		LogTimeFormat:      "",
		LogToStdout:        LogToStdoutProxy,
		MetricsMaxInMemory: 1000,
		CaptureBuffer:      5,
		GlobalTTL:          0,
		UnloadTimeout:      DEFAULT_UNLOAD_TIMEOUT,
		MaxRequestBodyMB:   DEFAULT_MAX_REQUEST_BODY_MB,
		UI: UIConfig{Activity: UIActivityConfig{SessionID: []string{
			"X-Session-ID",
			"X-Litellm-Session-Id",
		}}},
	}
	decoder := yaml.NewDecoder(bytes.NewReader(resolvedYAML))
	decoder.KnownFields(true)
	if err = decoder.Decode(&config); err != nil {
		return Config{}, err
	}
	config.Macros = macroConfig.Macros
	for modelID, modelConfig := range config.Models {
		modelConfig.Macros = macroConfig.Models[modelID].Macros
		config.Models[modelID] = modelConfig
	}

	if config.HealthCheckTimeout < 15 {
		config.HealthCheckTimeout = 15
	}

	// Apply defaults for performance config when section is missing
	if config.Performance.Every == 0 {
		config.Performance.Every = 5 * time.Second
	}
	if err = config.Performance.Validate(); err != nil {
		return Config{}, fmt.Errorf("performance: %w", err)
	}

	if config.StartPort < 1 {
		return Config{}, fmt.Errorf("startPort must be greater than 1")
	}

	if config.GlobalTTL < 0 {
		return Config{}, fmt.Errorf("globalTTL must be >= 0")
	}

	if config.UnloadTimeout < 0 {
		return Config{}, fmt.Errorf("unloadTimeout must be >= 0")
	}
	if config.UnloadTimeout == 0 {
		config.UnloadTimeout = DEFAULT_UNLOAD_TIMEOUT
	}

	if config.GlobalConcurrencyLimit < 0 {
		return Config{}, fmt.Errorf("globalConcurrencyLimit must be >= 0")
	}

	if config.MaxRequestBodyMB < 1 {
		return Config{}, fmt.Errorf("maxRequestBodyMB must be >= 1")
	}

	config.UI.Activity.SessionID = normalizeHeaderNames(config.UI.Activity.SessionID)

	if config.Store != nil {
		if err := validateStore(config.Store); err != nil {
			return Config{}, err
		}
	}

	// Apply default for upstream.ignorePaths when not specified. The default
	// matches common static-asset suffixes so they do not trigger a swap.
	if len(config.Upstream.IgnorePaths) == 0 {
		config.Upstream.IgnorePaths = DefaultUpstreamIgnorePaths()
	}

	if err := config.UI.Session.Validate(); err != nil {
		return Config{}, fmt.Errorf("ui.session.%w", err)
	}

	if err := config.Security.CORS.Validate(); err != nil {
		return Config{}, fmt.Errorf("security.cors: %w", err)
	}

	if _, _, _, err := ParseLogToStdout(config.LogToStdout); err != nil {
		return Config{}, err
	}

	// Populate the aliases map
	config.aliases = make(map[string]string)
	for modelName, modelConfig := range config.Models {
		for _, alias := range modelConfig.Aliases {
			if alias == modelName {
				return Config{}, fmt.Errorf("model %s alias must not equal its own model ID", modelName)
			}
			if _, found := config.Models[alias]; found {
				return Config{}, fmt.Errorf("model %s alias %q conflicts with an existing model ID", modelName, alias)
			}
			if _, found := config.aliases[alias]; found {
				return Config{}, fmt.Errorf("duplicate alias %s found in model: %s", alias, modelName)
			}
			config.aliases[alias] = modelName
		}
	}

	// Sort model IDs for deterministic validation and normalization.
	modelIds := make([]string, 0, len(config.Models))
	for modelId := range config.Models {
		modelIds = append(modelIds, modelId)
	}
	sort.Strings(modelIds)

	for _, modelId := range modelIds {
		modelConfig := config.Models[modelId]
		modelConfig.HealthCheckTimeout = config.HealthCheckTimeout
		if modelId == ComfyUIModelID {
			if modelConfig.ConcurrencyLimit < comfyUIConcurrencyLimit {
				modelConfig.ConcurrencyLimit = comfyUIConcurrencyLimit
			}
			modelConfig.Compat.IgnoreWebsockets = true
		}

		// set model TTL to globalTTL it is the default value
		if modelConfig.UnloadAfter == MODEL_CONFIG_DEFAULT_TTL {
			modelConfig.UnloadAfter = config.GlobalTTL
		}

		if modelConfig.UnloadAfter < 0 {
			return Config{}, fmt.Errorf("model %s: invalid TTL value %d", modelId, modelConfig.UnloadAfter)
		}

		// set model unloadTimeout to the global value when left at the default
		if modelConfig.UnloadTimeout < 0 {
			return Config{}, fmt.Errorf("model %s: invalid unloadTimeout value %d", modelId, modelConfig.UnloadTimeout)
		}
		if modelConfig.UnloadTimeout == 0 {
			modelConfig.UnloadTimeout = config.UnloadTimeout
		}

		if err := modelConfig.Capabilities.Validate(); err != nil {
			return Config{}, fmt.Errorf("model %s: %w", modelId, err)
		}
		if err := validateModelCapacity(modelConfig); err != nil {
			return Config{}, fmt.Errorf("model %s: %w", modelId, err)
		}
		if err := modelConfig.Timeouts.Validate(); err != nil {
			return Config{}, fmt.Errorf("model %s: %w", modelId, err)
		}

		// Auto-register setParamsByID keys as aliases (skip the model's own ID)
		for key := range modelConfig.Filters.SetParamsByID {
			if key == modelId {
				continue
			}
			if _, exists := config.Models[key]; exists {
				return Config{}, fmt.Errorf("model %s filters.setParamsByID: key '%s' conflicts with an existing model ID", modelId, key)
			}
			if existingModel, exists := config.aliases[key]; exists {
				if existingModel != modelId {
					return Config{}, fmt.Errorf("duplicate alias '%s' in model %s filters.setParamsByID, already used by model %s", key, modelId, existingModel)
				}
				continue // already registered as explicit alias for this model
			}
			config.aliases[key] = modelId
			modelConfig.Aliases = append(modelConfig.Aliases, key)
		}

		if _, err := url.Parse(modelConfig.Proxy); err != nil {
			return Config{}, fmt.Errorf("model %s: invalid proxy URL: %w", modelId, err)
		}

		if modelConfig.SendLoadingState == nil {
			v := config.SendLoadingState
			modelConfig.SendLoadingState = &v
		}

		config.Models[modelId] = modelConfig
	}

	// Normalize routing config. The legacy top-level `matrix`/`groups` keys and
	// the new `routing.router` block are mutually exclusive: a config may use
	// either style, never both.
	hasTopLevel := config.Matrix != nil || config.Groups != nil
	rtr := config.Routing.Router
	hasRouting := rtr.Use != "" || rtr.Settings.Matrix != nil || len(rtr.Settings.Groups) > 0 || rtr.Settings.Capacity != nil

	if hasTopLevel && hasRouting {
		return Config{}, fmt.Errorf("config uses both the legacy top-level 'matrix'/'groups' keys and the new 'routing.router' block; please migrate the top-level keys into 'routing.router' and remove them")
	}

	if !hasTopLevel {
		// Multiple engines may be defined under routing.router.settings;
		// routing.router.use selects which one is active, so there is no conflict.
		rs := config.Routing.Router.Settings
		switch config.Routing.Router.Use {
		case "capacity":
			unresolvedAutomaticPlacement := false
			if rs.Capacity != nil && rs.Capacity.Placement != nil {
				if resolveAutomaticPlacement {
					if err := ResolveAutomaticPlacementGPUs(rs.Capacity.Placement); err != nil {
						return Config{}, fmt.Errorf("routing.router.settings.capacity.placement: %w", err)
					}
				} else {
					applyAutomaticPlacementFallback(rs.Capacity.Placement, fallback)
					unresolvedAutomaticPlacement = automaticPlacementNeedsDetection(rs.Capacity.Placement)
				}
			}
			if unresolvedAutomaticPlacement {
				if rs.Capacity.Pools != nil {
					return Config{}, fmt.Errorf("routing.router.settings.capacity: capacity.pools and capacity.placement are mutually exclusive")
				}
			} else if err := ValidateCapacity(rs.Capacity, config.Models); err != nil {
				return Config{}, fmt.Errorf("routing.router.settings.capacity: %w", err)
			}
		case "matrix":
			if rs.Matrix == nil {
				return Config{}, fmt.Errorf("routing.router.use is 'matrix' but routing.router.settings.matrix is not set")
			}
			config.Matrix = rs.Matrix
		case "group", "":
			config.Groups = rs.Groups
		default:
			return Config{}, fmt.Errorf("routing.router.use: unknown router %q (valid: group, matrix, capacity)", config.Routing.Router.Use)
		}
	}

	// groups XOR matrix
	if config.Matrix != nil && len(config.Groups) > 0 {
		return Config{}, fmt.Errorf("config cannot use both 'groups' and 'matrix'")
	}

	if config.Matrix != nil {
		if err := ValidateMatrix(config.Matrix, config.Models); err != nil {
			return Config{}, fmt.Errorf("matrix: %w", err)
		}
	} else if rtr.Use != "capacity" {
		config = AddDefaultGroupToConfig(config)

		// Validate group members
		memberUsage := make(map[string]string)
		for groupID, groupConfig := range config.Groups {
			prevSet := make(map[string]bool)
			for _, member := range groupConfig.Members {
				if _, found := prevSet[member]; found {
					return Config{}, fmt.Errorf("duplicate model member %s found in group: %s", member, groupID)
				}
				prevSet[member] = true

				// groups are keyed by model ID; an alias member would leave its
				// model in the default group without an error, and any other
				// unknown member would stop the group router at startup
				if _, isModel := config.Models[member]; !isModel {
					if realName, isAlias := config.RealModelName(member); isAlias {
						return Config{}, fmt.Errorf("model member %s in group %s is an alias of %s, use the model ID", member, groupID, realName)
					}
					return Config{}, fmt.Errorf("model member %s in group %s is not a defined model", member, groupID)
				}

				if existingGroup, exists := memberUsage[member]; exists {
					return Config{}, fmt.Errorf("model member %s is used in multiple groups: %s and %s", member, existingGroup, groupID)
				}
				memberUsage[member] = groupID
			}
		}
	}

	// Build the canonical Config.Routing from the effective result. Both legacy
	// and new-style configs converge here. The Matrix pointer is shared so the
	// compiled matrix program stays in one place.
	if config.Matrix != nil {
		config.Routing.Router.Use = "matrix"
	} else if rtr.Use != "capacity" {
		config.Routing.Router.Use = "group"
	}
	config.Routing.Router.Settings.Matrix = config.Matrix
	config.Routing.Router.Settings.Groups = config.Groups

	if config.Routing.Scheduler.Use == "" {
		config.Routing.Scheduler.Use = "fifo"
	}
	if config.Routing.Scheduler.Use != "fifo" {
		return Config{}, fmt.Errorf("routing.scheduler.use: unknown scheduler %q (valid: fifo)", config.Routing.Scheduler.Use)
	}
	if priority := config.Routing.Scheduler.Settings.Fifo.Priority; len(priority) > 0 {
		// the scheduler looks up priorities by model ID, so resolve aliases
		byID := make(map[string]int, len(priority))
		for modelID, p := range priority {
			realID, found := config.RealModelName(modelID)
			if !found {
				return Config{}, fmt.Errorf("routing.scheduler.settings.fifo.priority references unknown model %q", modelID)
			}
			if _, dup := byID[realID]; dup {
				return Config{}, fmt.Errorf("routing.scheduler.settings.fifo.priority lists model %q more than once (by ID or alias)", realID)
			}
			byID[realID] = p
		}
		config.Routing.Scheduler.Settings.Fifo.Priority = byID
	}

	// Clean up hooks preload
	if len(config.Hooks.OnStartup.Preload) > 0 {
		var toPreload []string
		for _, modelID := range config.Hooks.OnStartup.Preload {
			modelID = strings.TrimSpace(modelID)
			if modelID == "" {
				continue
			}
			if real, found := config.RealModelName(modelID); found {
				toPreload = append(toPreload, real)
			}
		}
		config.Hooks.OnStartup.Preload = toPreload
	}

	// Validate API keys (env macros already substituted at string level)
	for i, apikey := range config.RequiredAPIKeys {
		if apikey == "" {
			return Config{}, fmt.Errorf("empty api key found in apiKeys")
		}
		if strings.Contains(apikey, " ") {
			return Config{}, fmt.Errorf("apiKeys[%d]: api key cannot contain spaces", i)
		}
	}
	if err := validateAuth(config); err != nil {
		return Config{}, err
	}
	if err := validateGrantHooks(config); err != nil {
		return Config{}, err
	}

	if config.ModelManager.Enabled {
		config.ModelManager = config.ModelManager.WithDefaults()
		if err := config.ModelManager.Validate(); err != nil {
			return Config{}, err
		}
	}

	if err := ValidatePeerNamespace(config); err != nil {
		return Config{}, err
	}
	config.peerModels = newPeerModels(config)

	if err := validateSelectors(config); err != nil {
		return Config{}, err
	}

	if err := validateProfiles(config); err != nil {
		return Config{}, err
	}

	if err := validateTailcatConfig(&config); err != nil {
		return Config{}, err
	}

	return config, nil
}

// ResolveAutomaticPlacementGPUs fills only omitted GPU entries and capacities
// from a current driver reading. Explicit operator values remain authoritative.
func ResolveAutomaticPlacementGPUs(placement *PlacementConfig) error {
	if placement == nil {
		return nil
	}
	if !automaticPlacementNeedsDetection(placement) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	detected, err := placementDriverQuery(ctx)
	if err != nil {
		return fmt.Errorf("automatic GPU capacity requires a healthy NVIDIA driver: %w", err)
	}
	byUUID := make(map[string]hw.NvidiaPlacementGPU, len(detected))
	for _, gpu := range detected {
		byUUID[gpu.UUID] = gpu
	}
	if len(placement.GPUs) == 0 {
		placement.GPUs = make([]PlacementGPU, 0, len(detected))
		for _, gpu := range detected {
			placement.GPUs = append(placement.GPUs, PlacementGPU{UUID: gpu.UUID, CapacityMiB: gpu.TotalMiB - gpu.ReservedMiB, AutoCapacity: true})
		}
		return nil
	}
	for i := range placement.GPUs {
		if placement.GPUs[i].CapacityMiB != 0 || placement.GPUs[i].CapacityExplicitZero {
			continue
		}
		gpu, ok := byUUID[placement.GPUs[i].UUID]
		if !ok {
			return fmt.Errorf("GPU %q has no capacityMiB and was not found by the driver", placement.GPUs[i].UUID)
		}
		placement.GPUs[i].CapacityMiB = gpu.TotalMiB - gpu.ReservedMiB
		placement.GPUs[i].AutoCapacity = true
	}
	return nil
}

func automaticPlacementNeedsDetection(placement *PlacementConfig) bool {
	if placement == nil {
		return false
	}
	if len(placement.GPUs) == 0 {
		return true
	}
	for _, gpu := range placement.GPUs {
		if gpu.CapacityMiB == 0 && !gpu.CapacityExplicitZero {
			return true
		}
	}
	return false
}

func applyAutomaticPlacementFallback(placement, fallback *PlacementConfig) {
	if placement == nil || fallback == nil {
		return
	}
	byUUID := make(map[string]PlacementGPU, len(fallback.GPUs))
	for _, gpu := range fallback.GPUs {
		if gpu.AutoCapacity {
			byUUID[gpu.UUID] = gpu
		}
	}
	if len(placement.GPUs) == 0 {
		for _, gpu := range fallback.GPUs {
			if !gpu.AutoCapacity {
				return
			}
			placement.GPUs = append(placement.GPUs, gpu)
		}
		return
	}
	for i := range placement.GPUs {
		gpu := &placement.GPUs[i]
		if gpu.CapacityMiB != 0 || gpu.CapacityExplicitZero {
			continue
		}
		if resolved, ok := byUUID[gpu.UUID]; ok {
			gpu.CapacityMiB = resolved.CapacityMiB
			gpu.AutoCapacity = true
		}
	}
}

func validateProfiles(config Config) error {
	for profileName, profile := range config.Profiles {
		if strings.TrimSpace(profileName) == "" {
			return fmt.Errorf("profiles: profile names cannot be empty")
		}
		if len(profile.Pins) == 0 {
			return fmt.Errorf("profiles.%s.pins must contain at least one entry", profileName)
		}
		for pin, target := range profile.Pins {
			if strings.TrimSpace(pin) == "" {
				return fmt.Errorf("profiles.%s.pins: pin names cannot be empty", profileName)
			}
			if target == "" {
				continue
			}
			if _, found := config.ResolveBaseModel(target); !found {
				if _, found := config.Selectors[target]; found {
					continue
				}
				return fmt.Errorf("profiles.%s.pins.%s references unknown model %q", profileName, pin, target)
			}
		}
	}
	if profile := config.Hooks.OnStartup.Profile; profile != "" {
		if _, found := config.Profiles[profile]; !found {
			return fmt.Errorf("hooks.on_startup.profile references unknown profile %q", profile)
		}
	}
	return nil
}

func normalizeHeaderNames(names []string) []string {
	normalized := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, name)
	}
	return normalized
}

// validateStore checks the store section: store.path must be a writable file
// location, and so must the captures file derived from it when captures are
// persisted.
func validateStore(st *Store) error {
	if err := validateStorePath("store.path", strings.TrimSpace(st.Path)); err != nil {
		return err
	}
	if capturesPath := st.CapturesPath(); capturesPath != "" {
		if err := validateStorePath("store.persistCaptures", capturesPath); err != nil {
			return err
		}
	}
	return nil
}
