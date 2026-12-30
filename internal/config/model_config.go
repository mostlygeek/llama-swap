package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	MODEL_CONFIG_DEFAULT_TTL = -1

	// MODEL_CONFIG_DEFAULT_ASYNC_WAIT is in seconds.
	MODEL_CONFIG_DEFAULT_ASYNC_WAIT = 60
	MODEL_CONFIG_DEFAULT_PROXY      = "http://localhost:${PORT}"
	comfyUIConcurrencyLimit         = 999

	// ComfyUIModelID identifies the model used by the /comfyui endpoint.
	ComfyUIModelID = "comfyui_auto"

	// AudioCppModelID identifies the model used by the /audiocpp endpoint.
	AudioCppModelID = "audiocpp_auto"
)

var validModalities = map[string]struct{}{
	"text":  {},
	"audio": {},
	"image": {},
	"video": {},
}

// validOutModalities adds "decisions", the only output of llama.cpp decision
// models, which answer /v1/systemone and generate no text.
var validOutModalities = map[string]struct{}{
	"text":      {},
	"audio":     {},
	"image":     {},
	"video":     {},
	"decisions": {},
}

// ModelCapConfig defines what modalities and features a model supports.
// Used in /v1/models to inform clients. An empty block (all zero values) is
// treated as not configured.
type ModelCapConfig struct {
	In         []string `yaml:"in" json:"in,omitempty"`
	Out        []string `yaml:"out" json:"out,omitempty"`
	Tools      bool     `yaml:"tools" json:"tools,omitempty"`
	Reranker   bool     `yaml:"reranker" json:"reranker,omitempty"`
	Embeddings bool     `yaml:"embeddings" json:"embeddings,omitempty"`
	Context    int      `yaml:"context" json:"context,omitempty"`

	// Reasoning is true when the model accepts a reasoning effort selector.
	// ReasoningEfforts lists the levels it accepts, in display order. Both are
	// discovered from upstreams that report them.
	Reasoning        bool     `yaml:"reasoning" json:"reasoning,omitempty"`
	ReasoningEfforts []string `yaml:"reasoning_efforts" json:"reasoning_efforts,omitempty"`

	// Voices, when set, is returned as the response to
	// GET /v1/audio/voices?model={id} instead of asking the upstream. It is
	// never discovered and never rendered into /v1/models, so Empty and Merge
	// leave it alone.
	Voices []string `yaml:"voices" json:"-"`

	// DisableAuto turns off automatic capability discovery for this model.
	// It is a switch, not a capability, so Empty ignores it and it is never
	// rendered into /v1/models.
	DisableAuto bool `yaml:"disableAuto" json:"-"`
}

// SupportsReasoning reports whether the model advertises reasoning support,
// either explicitly or by listing effort levels.
func (c ModelCapConfig) SupportsReasoning() bool {
	return c.Reasoning || len(c.ReasoningEfforts) > 0
}

// UnmarshalYAML accepts reasoning as either a boolean (the usual capability
// flag) or an object shaped like the metadata block clients read
// ({supported, efforts}). It also accepts camelCase aliases for the
// reasoning_effort* keys.
func (c *ModelCapConfig) UnmarshalYAML(node *yaml.Node) error {
	type rawCapConfig struct {
		In                    []string  `yaml:"in"`
		Out                   []string  `yaml:"out"`
		Tools                 bool      `yaml:"tools"`
		Reranker              bool      `yaml:"reranker"`
		Embeddings            bool      `yaml:"embeddings"`
		Context               int       `yaml:"context"`
		Reasoning             yaml.Node `yaml:"reasoning"`
		ReasoningEfforts      []string  `yaml:"reasoning_efforts"`
		ReasoningEffortsCamel []string  `yaml:"reasoningEfforts"`
		ReasoningLevels       []string  `yaml:"reasoning_effort_levels"`
		Voices                []string  `yaml:"voices"`
		DisableAuto           bool      `yaml:"disableAuto"`
	}
	var raw rawCapConfig
	if err := node.Decode(&raw); err != nil {
		return err
	}
	c.In = raw.In
	c.Out = raw.Out
	c.Tools = raw.Tools
	c.Reranker = raw.Reranker
	c.Embeddings = raw.Embeddings
	c.Context = raw.Context
	c.Voices = raw.Voices
	c.DisableAuto = raw.DisableAuto
	c.ReasoningEfforts = firstNonEmpty(raw.ReasoningEfforts, raw.ReasoningEffortsCamel, raw.ReasoningLevels)
	if raw.Reasoning.Kind == 0 || raw.Reasoning.Tag == "!!null" {
		return nil
	}
	switch raw.Reasoning.Kind {
	case yaml.ScalarNode:
		var supported bool
		if err := raw.Reasoning.Decode(&supported); err != nil {
			return fmt.Errorf("capabilities.reasoning: %w", err)
		}
		c.Reasoning = supported
	case yaml.SequenceNode:
		var efforts []string
		if err := raw.Reasoning.Decode(&efforts); err != nil {
			return fmt.Errorf("capabilities.reasoning: %w", err)
		}
		c.ReasoningEfforts = append(c.ReasoningEfforts, efforts...)
	case yaml.MappingNode:
		for i := 0; i+1 < len(raw.Reasoning.Content); i += 2 {
			key, value := raw.Reasoning.Content[i].Value, raw.Reasoning.Content[i+1]
			switch key {
			case "supported", "enabled":
				if err := value.Decode(&c.Reasoning); err != nil {
					return fmt.Errorf("capabilities.reasoning.%s: %w", key, err)
				}
			case "efforts", "reasoning_efforts":
				var efforts []string
				if value.Kind == yaml.MappingNode {
					// A map of effort name to budget still names the levels.
					for j := 0; j+1 < len(value.Content); j += 2 {
						efforts = append(efforts, value.Content[j].Value)
					}
				} else if err := value.Decode(&efforts); err != nil {
					return fmt.Errorf("capabilities.reasoning.%s: %w", key, err)
				}
				c.ReasoningEfforts = append(c.ReasoningEfforts, efforts...)
			}
		}
	}
	return nil
}

func firstNonEmpty(lists ...[]string) []string {
	for _, list := range lists {
		if len(list) > 0 {
			return list
		}
	}
	return nil
}

// Empty returns true when all capability fields are at their zero values.
// DisableAuto is deliberately excluded: a block that only turns discovery off
// still advertises nothing, so it must render as if it were absent.
func (c ModelCapConfig) Empty() bool {
	return len(c.In) == 0 && len(c.Out) == 0 && !c.Tools && !c.Reranker && !c.Embeddings && c.Context == 0 &&
		!c.Reasoning && len(c.ReasoningEfforts) == 0
}

// Merge returns c with every field left at its zero value filled in from
// auto. Configured values always win, field by field, so a model that sets
// only capabilities.tools still picks up a discovered context length.
//
// A field explicitly set to its zero value in the config is indistinguishable
// from an omitted one, so `tools: false` cannot override a discovered true.
// Use capabilities.disableAuto to suppress discovery for the model instead.
//
// DisableAuto is carried over from c unchanged; auto never sets it.
func (c ModelCapConfig) Merge(auto ModelCapConfig) ModelCapConfig {
	merged := c
	if len(merged.In) == 0 {
		merged.In = auto.In
	}
	if len(merged.Out) == 0 {
		merged.Out = auto.Out
	}
	if !merged.Tools {
		merged.Tools = auto.Tools
	}
	if !merged.Reranker {
		merged.Reranker = auto.Reranker
	}
	if !merged.Embeddings {
		merged.Embeddings = auto.Embeddings
	}
	if merged.Context == 0 {
		merged.Context = auto.Context
	}
	if !merged.Reasoning {
		merged.Reasoning = auto.Reasoning
	}
	if len(merged.ReasoningEfforts) == 0 {
		merged.ReasoningEfforts = auto.ReasoningEfforts
	}
	return merged
}

// Validate checks that all modality values are recognized and context is
// non-negative. Returns an error if any value is invalid.
func (c ModelCapConfig) Validate() error {
	for _, m := range c.In {
		if _, ok := validModalities[m]; !ok {
			return fmt.Errorf("capabilities.in: invalid modality %q, must be one of: text, audio, image, video", m)
		}
	}
	for _, m := range c.Out {
		if _, ok := validOutModalities[m]; !ok {
			return fmt.Errorf("capabilities.out: invalid modality %q, must be one of: text, audio, image, video, decisions", m)
		}
	}
	if c.Context < 0 {
		return errors.New("capabilities.context: must be >= 0")
	}
	seen := make(map[string]struct{}, len(c.ReasoningEfforts))
	for _, effort := range c.ReasoningEfforts {
		trimmed := strings.TrimSpace(effort)
		if trimmed == "" {
			return errors.New("capabilities.reasoning_efforts: effort must not be empty")
		}
		if trimmed != effort {
			return fmt.Errorf("capabilities.reasoning_efforts: effort %q must not have leading or trailing whitespace", effort)
		}
		if _, ok := seen[effort]; ok {
			return fmt.Errorf("capabilities.reasoning_efforts: duplicate effort %q", effort)
		}
		seen[effort] = struct{}{}
	}
	return nil
}

// TimeoutsConfig holds timeout settings for proxy connections
// 0 = no timeout
type TimeoutsConfig struct {
	Connect        int `yaml:"connect"`
	KeepAlive      int `yaml:"keepalive"`
	ResponseHeader int `yaml:"responseHeader"`
	TLSHandshake   int `yaml:"tlsHandshake"`
	ExpectContinue int `yaml:"expectContinue"`
	IdleConn       int `yaml:"idleConn"`
}

// Validate rejects a negative connect or tlsHandshake timeout. Go reads a
// negative net.Dialer Timeout or http.Transport TLSHandshakeTimeout as a
// deadline that has already passed, so every dial or TLS handshake to the
// upstream would fail at once; 0 disables the timeout.
func (t TimeoutsConfig) Validate() error {
	if t.Connect < 0 {
		return errors.New("timeouts.connect must be >= 0 (0 disables it)")
	}
	if t.TLSHandshake < 0 {
		return errors.New("timeouts.tlsHandshake must be >= 0 (0 disables it)")
	}
	return nil
}

// CompatConfig holds compatibility settings for upstream applications.
type CompatConfig struct {
	// IgnoreWebsockets prevents websocket connections from participating in
	// model lifecycle activity such as swapping, concurrency, and TTL tracking.
	IgnoreWebsockets bool `yaml:"ignoreWebsockets"`
}

// AsyncConfig configures APIs that work in the background after answering,
// such as /v1/videos and /sdcpp/v1/vid_gen.
type AsyncConfig struct {
	// Wait is how many seconds a finished job keeps its model from being
	// swapped out when its result has not been downloaded. 0 has no limit.
	Wait int `yaml:"wait"`
}

type ModelConfig struct {
	Cmd           string   `yaml:"cmd"`
	CmdStop       string   `yaml:"cmdStop"`
	Proxy         string   `yaml:"proxy"`
	Aliases       []string `yaml:"aliases"`
	Env           []string `yaml:"env"`
	CheckEndpoint string   `yaml:"checkEndpoint"`
	UnloadAfter   int      `yaml:"ttl"`
	UnloadTimeout int      `yaml:"unloadTimeout"`
	Unlisted      bool     `yaml:"unlisted"`
	UseModelName  string   `yaml:"useModelName"`

	// Capacities declares resource usage for the capacity router. Missing pools
	// consume zero; higher EvictCost favors keeping this model resident.
	Capacities map[string]int64 `yaml:"capacities"`
	EvictCost  int64            `yaml:"evict_cost"`

	// #179 for /v1/models
	Name        string `yaml:"name"`
	Description string `yaml:"description"`

	// Limit concurrency of HTTP requests to process
	ConcurrencyLimit int `yaml:"concurrencyLimit"`

	// Model filters see issue #174
	Filters ModelFilters `yaml:"filters"`

	// Macros: see #264
	// Model level macros take precedence over the global macros
	Macros MacroList `yaml:"macros"`

	// Metadata: see #264
	// Arbitrary metadata that can be exposed through the API
	Metadata map[string]any `yaml:"metadata"`

	// override global setting
	SendLoadingState *bool `yaml:"sendLoadingState"`

	// Timeout settings for proxy connections
	Timeouts TimeoutsConfig `yaml:"timeouts"`

	// DisableKeepAlives opens a new upstream connection for every request
	// instead of reusing pooled ones. Works around upstreams that advertise
	// keep-alive and then close the connection (#1205).
	DisableKeepAlives bool `yaml:"disableKeepAlives"`

	// DisablePassthroughAuth strips the client's Authorization and
	// x-api-key headers before proxying to the upstream.
	DisablePassthroughAuth bool `yaml:"disablePassthroughAuth"`

	// Compatibility settings for upstream applications.
	Compat CompatConfig `yaml:"compat"`

	// Async configures background jobs.
	Async AsyncConfig `yaml:"async"`

	// Capabilities defines what modalities and features the model supports.
	Capabilities ModelCapConfig `yaml:"capabilities"`

	// Copy of HealthCheckTimeout from global config
	HealthCheckTimeout int `yaml:"healthCheckTimeout"`

	// Cmd and Proxy with ${PORT} left unexpanded, for Hash. Both are empty
	// when the model was not assigned a port.
	portlessCmd   string
	portlessProxy string
}

// Hash returns a short hash for use in cache keys. It covers only what decides
// which upstream answers for the model: cmd, proxy and useModelName. Do not use
// it to detect config changes, since edits to other fields leave it the same.
//
// An automatically assigned ${PORT} is left out because it shifts when other
// models are added or removed.
func (m ModelConfig) Hash() string {
	cmd, proxy := m.Cmd, m.Proxy
	if m.portlessCmd != "" {
		cmd, proxy = m.portlessCmd, m.portlessProxy
	}
	sum := sha256.Sum256([]byte(cmd + "\x00" + proxy + "\x00" + m.UseModelName))
	return hex.EncodeToString(sum[:4])
}

// UnmarshalYAML applies model defaults and checks capacity values before YAML
// numeric conversions can truncate fractional requirements or eviction costs.
func (m *ModelConfig) UnmarshalYAML(node *yaml.Node) error {
	type rawModelConfig ModelConfig
	defaults := rawModelConfig{
		Cmd:              "",
		CmdStop:          "",
		Proxy:            MODEL_CONFIG_DEFAULT_PROXY,
		Aliases:          []string{},
		Env:              []string{},
		CheckEndpoint:    "/health",
		UnloadAfter:      MODEL_CONFIG_DEFAULT_TTL, // use GlobalTTL
		UnloadTimeout:    0,                        // use global UnloadTimeout
		Unlisted:         false,
		UseModelName:     "",
		ConcurrencyLimit: 0,
		Name:             "",
		Description:      "",

		// matches http.DefaultTransport
		Timeouts: TimeoutsConfig{
			Connect:        30,
			KeepAlive:      30,
			ResponseHeader: 0,
			TLSHandshake:   10,
			ExpectContinue: 1,
			IdleConn:       90,
		},

		Async: AsyncConfig{Wait: MODEL_CONFIG_DEFAULT_ASYNC_WAIT},
	}

	// the default cmdStop to taskkill /f /t /pid ${PID}
	if runtime.GOOS == "windows" {
		defaults.CmdStop = "taskkill /f /t /pid ${PID}"
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		if key == "capacities" {
			if err := validateCapacityMap(value, "capacities"); err != nil {
				return err
			}
		}
		if key == "evict_cost" && value.Tag != "!!int" {
			return fmt.Errorf("evict_cost must be an integer")
		}
	}
	if err := node.Decode(&defaults); err != nil {
		return err
	}

	*m = ModelConfig(defaults)
	return nil
}

func (m *ModelConfig) SanitizedCommand() ([]string, error) {
	return SanitizeCommand(m.Cmd)
}

// ModelFilters embeds Filters and adds legacy support for strip_params field
// See issue #174
type ModelFilters struct {
	Filters `yaml:",inline"`
}

func (m *ModelFilters) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type rawModelFilters ModelFilters
	defaults := rawModelFilters{}

	if err := unmarshal(&defaults); err != nil {
		return err
	}

	// Try to unmarshal with the old field name for backwards compatibility
	if defaults.StripParams == "" {
		var legacy struct {
			StripParams string `yaml:"strip_params"`
		}
		if legacyErr := unmarshal(&legacy); legacyErr != nil {
			return errors.New("failed to unmarshal legacy filters.strip_params: " + legacyErr.Error())
		}
		defaults.StripParams = legacy.StripParams
	}

	*m = ModelFilters(defaults)
	return nil
}

// SanitizedStripParams wraps Filters.SanitizedStripParams for backwards compatibility
// Returns ([]string, error) to match existing API
func (f ModelFilters) SanitizedStripParams() ([]string, error) {
	return f.Filters.SanitizedStripParams(), nil
}
