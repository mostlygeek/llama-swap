package config

import (
	"errors"
	"fmt"
	"gopkg.in/yaml.v3"
	"runtime"
	"strings"
)

const (
	MODEL_CONFIG_DEFAULT_TTL   = -1
	MODEL_CONFIG_DEFAULT_PROXY = "http://localhost:${PORT}"
	comfyUIConcurrencyLimit    = 999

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

var validReasoningEfforts = map[string]struct{}{
	"none":   {},
	"low":    {},
	"medium": {},
	"high":   {},
	"xhigh":  {},
}

// ModelReasoningConfig defines the reasoning modes and their token budgets.
// A non-empty Efforts map marks a model as supporting reasoning selection.
type ModelReasoningConfig struct {
	Default string         `yaml:"default"`
	Efforts map[string]int `yaml:"efforts"`
}

func (c ModelReasoningConfig) Enabled() bool {
	return len(c.Efforts) > 0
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
	In              []string             `yaml:"in" json:"in,omitempty"`
	Out             []string             `yaml:"out" json:"out,omitempty"`
	Tools           bool                 `yaml:"tools" json:"tools,omitempty"`
	Reranker        bool                 `yaml:"reranker" json:"reranker,omitempty"`
	Context         int                  `yaml:"context" json:"context,omitempty"`
	MaxOutputTokens int                  `yaml:"max_output_tokens" json:"max_output_tokens,omitempty"`
	Reasoning       ModelReasoningConfig `yaml:"reasoning" json:"reasoning,omitempty"`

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

// Empty returns true when all capability fields are at their zero values.
// DisableAuto is deliberately excluded: a block that only turns discovery off
// still advertises nothing, so it must render as if it were absent.
func (c ModelCapConfig) Empty() bool {
	return len(c.In) == 0 && len(c.Out) == 0 && !c.Tools && !c.Reranker && c.Context == 0 && c.MaxOutputTokens == 0 && !c.Reasoning.Enabled() && c.Reasoning.Default == ""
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
	if merged.Context == 0 {
		merged.Context = auto.Context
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
	if c.MaxOutputTokens < 0 {
		return errors.New("capabilities.max_output_tokens: must be >= 0")
	}
	if c.Context > 0 && c.MaxOutputTokens > c.Context {
		return errors.New("capabilities.max_output_tokens: must be <= capabilities.context")
	}
	if !c.Reasoning.Enabled() {
		if c.Reasoning.Default != "" {
			return errors.New("capabilities.reasoning.default: requires capabilities.reasoning.efforts")
		}
		return nil
	}
	if c.MaxOutputTokens == 0 {
		return errors.New("capabilities.reasoning: requires capabilities.max_output_tokens > 0")
	}
	if _, ok := validReasoningEfforts[c.Reasoning.Default]; !ok {
		return fmt.Errorf("capabilities.reasoning.default: invalid effort %q", c.Reasoning.Default)
	}
	if _, ok := c.Reasoning.Efforts[c.Reasoning.Default]; !ok {
		return fmt.Errorf("capabilities.reasoning.default: %q is not configured in capabilities.reasoning.efforts", c.Reasoning.Default)
	}
	for effort, budget := range c.Reasoning.Efforts {
		if _, ok := validReasoningEfforts[effort]; !ok {
			return fmt.Errorf("capabilities.reasoning.efforts: invalid effort %q", effort)
		}
		if effort == "none" {
			if budget != 0 {
				return errors.New("capabilities.reasoning.efforts.none: must be 0")
			}
			continue
		}
		if budget <= 0 {
			return fmt.Errorf("capabilities.reasoning.efforts.%s: must be > 0", effort)
		}
		if budget >= c.MaxOutputTokens {
			return fmt.Errorf("capabilities.reasoning.efforts.%s: must be less than capabilities.max_output_tokens", effort)
		}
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

// BusyCheckConfig lets llama-swap ask an upstream whether it is still working
// on something that no open HTTP request represents, e.g. a queued job of an
// asynchronous API such as ComfyUI. While the check reports busy the model is
// treated like one with in-flight requests: swaps will not evict it and the
// TTL will not unload it.
type BusyCheckConfig struct {
	// Endpoint is a path on the upstream that is polled with GET and returns
	// a JSON object, e.g. /queue.
	Endpoint string `yaml:"endpoint"`
	// Fields are top-level keys of that JSON object. The model is busy when
	// any of them holds a non-empty array or object, a non-zero number, a
	// non-empty string or true.
	Fields []string `yaml:"fields"`
	// Hold is how many seconds the model keeps counting as busy after the
	// check stops reporting work. It gives clients time to fetch the result
	// of a finished job before a swap or TTL unload stops the upstream.
	Hold int `yaml:"hold"`
}

// Enabled reports whether a busy check is configured.
func (c BusyCheckConfig) Enabled() bool { return c.Endpoint != "" }

// Validate checks that an enabled busy check is usable.
func (c BusyCheckConfig) Validate() error {
	if c.Hold < 0 {
		return errors.New("busyCheck.hold must be >= 0")
	}
	if !c.Enabled() {
		if len(c.Fields) > 0 || c.Hold > 0 {
			return errors.New("busyCheck.fields and busyCheck.hold require busyCheck.endpoint")
		}
		return nil
	}
	if !strings.HasPrefix(c.Endpoint, "/") {
		return fmt.Errorf("busyCheck.endpoint must start with /, got %q", c.Endpoint)
	}
	if len(c.Fields) == 0 {
		return errors.New("busyCheck.fields must list at least one field")
	}
	for _, f := range c.Fields {
		if strings.TrimSpace(f) == "" {
			return errors.New("busyCheck.fields must not contain empty names")
		}
	}
	return nil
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
	Disabled      bool     `yaml:"disabled"`
	UseModelName  string   `yaml:"useModelName"`

	// Capacities declares resource usage for the capacity router. Missing
	// pools consume zero; higher EvictCost favors keeping this model resident.
	Capacities map[string]int64 `yaml:"capacities"`
	EvictCost  int64            `yaml:"evict_cost"`

	// PassthroughAnthropic forwards an inbound Anthropic /v1/messages request to
	// the backend unchanged instead of translating it to OpenAI. Set this when
	// the backend natively speaks the Anthropic Messages API.
	PassthroughAnthropic bool `yaml:"passthroughAnthropic"`

	// PassthroughOllama forwards inbound Ollama /api/* requests to the backend
	// unchanged instead of translating them to OpenAI. Set this when the backend
	// natively speaks the Ollama API.
	PassthroughOllama bool `yaml:"passthroughOllama"`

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

	// Pricing holds approximate token prices in USD per million tokens,
	// used by the UI's stats page to estimate request costs. A nil value
	// falls back to the top-level pricing.defaults.
	Pricing *PricingRates `yaml:"pricing"`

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

	// BusyCheck keeps a model loaded while the upstream reports unfinished
	// work that no open HTTP request represents.
	BusyCheck BusyCheckConfig `yaml:"busyCheck"`

	// Capabilities defines what modalities and features the model supports.
	Capabilities ModelCapConfig `yaml:"capabilities"`

	// Copy of HealthCheckTimeout from global config
	HealthCheckTimeout int `yaml:"healthCheckTimeout"`
}

func (m *ModelConfig) UnmarshalYAML(value *yaml.Node) error {
	unmarshal := func(out any) error { return value.Decode(out) }

	// Capacity fields are validated at the YAML node level so fractional,
	// quoted, null or duplicated values fail the load instead of being
	// silently truncated or defaulted (upstream #1242).
	for i := 0; i+1 < len(value.Content); i += 2 {
		key, v := value.Content[i].Value, value.Content[i+1]
		if key == "capacities" {
			if err := validateCapacityMap(v, "capacities"); err != nil {
				return err
			}
		}
		if key == "evict_cost" && v.Tag != "!!int" {
			return fmt.Errorf("evict_cost must be an integer")
		}
	}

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
		Disabled:         false,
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
	}

	// the default cmdStop to taskkill /f /t /pid ${PID}
	if runtime.GOOS == "windows" {
		defaults.CmdStop = "taskkill /f /t /pid ${PID}"
	}

	if err := unmarshal(&defaults); err != nil {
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
