// Package capcompat discovers what an upstream inference server can do and
// maps the answer onto llama-swap's model capabilities.
//
// Every supported server exposes /v1/models, and the owned_by field in that
// listing identifies the server family. Detect fetches the listing once, picks
// the matching Prober, and lets it query whatever else it needs. A server
// nobody recognises is not an error worth shouting about: llama-swap also
// fronts image, speech and transcription servers that have no capability
// surface at all.
//
// The data is only readable while the server is running, so callers cache what
// Detect returns. See Service.
package capcompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
)

// ErrUnsupportedUpstream is returned by Detect when no prober recognises the
// server. It is an expected outcome, not a failure to report loudly.
var ErrUnsupportedUpstream = errors.New("capcompat: unsupported upstream")

// Info is what Detect produces and what callers cache.
type Info struct {
	// Upstream is the server family that answered, e.g. "llama-server".
	Upstream hint.Upstream `json:"upstream"`
	// Capabilities is the discovered subset. Fields a server cannot report
	// are left at their zero value, never guessed.
	Capabilities config.ModelCapConfig `json:"capabilities"`
	// DetectedAt is when the probe ran.
	DetectedAt time.Time `json:"detected_at"`
}

// tokenCount treats placeholders such as "auto" as missing. One optional
// limit must not prevent discovery of every model in the same listing.
type tokenCount int

func (n *tokenCount) UnmarshalJSON(data []byte) error {
	value, err := strconv.Atoi(string(data))
	if err != nil || value < 0 {
		value = 0
	}
	*n = tokenCount(value)
	return nil
}

// ModelEntry is one record of an OpenAI-compatible /v1/models listing. It
// carries the union of the fields the supported servers add to the standard
// shape; a server that omits one leaves it at its zero value.
type ModelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`

	// MaxModelLen is vLLM's context length for this entry. Halogen reports
	// it too.
	MaxModelLen tokenCount `json:"max_model_len"`
	// ContextLength is the same number under the name Halogen also publishes.
	ContextLength tokenCount `json:"context_length"`
	// MaxContext is the name yamz publishes.
	MaxContext tokenCount `json:"max_context"`
	// ContextWindow is a fallback used by gateways.
	ContextWindow tokenCount `json:"context_window"`
	// Root and Parent are vLLM's adapter lineage. A LoRA adapter has a
	// non-empty Parent naming the base model it is served on top of.
	Root   string `json:"root"`
	Parent string `json:"parent"`

	// Architecture is llama-server's modality block for this entry.
	Architecture struct {
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`

	// Capabilities is kept raw because servers spell it differently: an
	// object with flags such as reasoning (Radiance, TensorFold), or a list
	// of names such as ["completion","tools","thinking"] (FastFlowLM).
	Capabilities json.RawMessage `json:"capabilities"`
	// SupportedParameters is the OpenAI-style parameter list. Servers name
	// reasoning support here when they have no capability object.
	SupportedParameters listingNames `json:"supported_parameters"`
	// ReasoningEfforts is a top-level spelling used by some servers; the
	// listing readers consult it alongside Capabilities.
	ReasoningEfforts listingNames `json:"reasoning_efforts"`
	// Gateways can expose the same levels in multiple client formats.
	// Keep both raw because other servers use different types here.
	Reasoning        json.RawMessage `json:"reasoning"`
	ReasoningOptions json.RawMessage `json:"reasoning_options"`
	// Metadata is a provider-specific model metadata object (Neuralwatt).
	Metadata json.RawMessage `json:"metadata"`

	// Meta is the model metadata block llama-server and Halogen both use.
	Meta struct {
		// NCtx is the context actually loaded. NCtxTrain is the model's
		// training limit, which is usually larger and is never a capability.
		NCtx      tokenCount `json:"n_ctx"`
		NCtxTrain tokenCount `json:"n_ctx_train"`
		NParams   int        `json:"n_params"`
	} `json:"meta"`
}

// ContextTokens returns the usable context length this entry reports, or 0
// when it reports none.
//
// Servers spell it differently, so the names are tried in order of how
// specific they are: max_model_len, then context_length, then max_context,
// then meta.n_ctx. Use context_window only when none of those is set.
// meta.n_ctx_train is the training limit and can exceed the loaded window.
func (e ModelEntry) ContextTokens() int {
	for _, limit := range [...]tokenCount{e.MaxModelLen, e.ContextLength, e.MaxContext, e.Meta.NCtx, e.ContextWindow} {
		if limit > 0 {
			return int(limit)
		}
	}
	return 0
}

// listingOnlyCaps builds capabilities for a server whose model listing is the
// only thing it exposes to this package: text in and out, plus whatever
// context length the matched entry reports.
//
// Find skips adapter entries, whose context belongs to the adapter rather
// than to the base model being served.
func listingOnlyCaps(models ModelsResponse, modelName string) config.ModelCapConfig {
	caps := config.ModelCapConfig{
		In:  []string{"text"},
		Out: []string{"text"},
	}
	if entry, found := models.Find(modelName); found {
		caps.Context = entry.ContextTokens()
		applyEntryReasoning(entry, &caps)
	}
	return caps
}

// applyEntryReasoning copies reasoning metadata a /v1/models entry advertises
// into caps. Servers disagree on shape, so both capability objects and name
// lists are accepted, along with the parameter list and top-level fields.
func applyEntryReasoning(entry ModelEntry, caps *config.ModelCapConfig) {
	supported, efforts := entryReasoning(entry)
	if supported {
		caps.Reasoning = true
	}
	if len(efforts) > 0 {
		caps.Reasoning = true
		caps.ReasoningEfforts = efforts
	}
}

func entryReasoning(entry ModelEntry) (bool, []string) {
	supported := false
	var efforts []string
	var effort map[string]any

	if raw := strings.TrimSpace(string(entry.Capabilities)); raw != "" {
		switch raw[0] {
		case '{':
			var obj map[string]any
			if json.Unmarshal(entry.Capabilities, &obj) == nil {
				for _, key := range []string{"reasoning", "thinking"} {
					if b, ok := obj[key].(bool); ok && b {
						supported = true
					}
				}
				thinking, _ := obj["thinking"].(map[string]any)
				effort, _ = obj["effort"].(map[string]any)
				if thinking["supported"] == true || effort["supported"] == true {
					supported = true
				}
				if nested, ok := obj["reasoning"].(map[string]any); ok {
					if b, ok := nested["supported"].(bool); ok && b {
						supported = true
					}
					for _, key := range []string{"efforts", "reasoning_efforts"} {
						efforts = append(efforts, anyStringList(nested[key])...)
					}
				}
				for _, key := range []string{"reasoning_efforts", "reasoningEfforts", "reasoning_effort_levels", "efforts"} {
					efforts = append(efforts, anyStringList(obj[key])...)
				}
			}
		case '[':
			var names []any
			if json.Unmarshal(entry.Capabilities, &names) == nil {
				for _, name := range anyStringList(names) {
					if strings.EqualFold(name, "reasoning") || strings.EqualFold(name, "thinking") {
						supported = true
					}
				}
			}
		}
	}

	if raw := strings.TrimSpace(string(entry.Metadata)); raw != "" && raw[0] == '{' {
		var metadata map[string]any
		if json.Unmarshal(entry.Metadata, &metadata) == nil {
			if caps, ok := metadata["capabilities"].(map[string]any); ok {
				for _, key := range []string{"reasoning", "reasoning_effort", "thinking"} {
					if b, ok := caps[key].(bool); ok && b {
						supported = true
					}
				}
			}
			if nested, ok := metadata["reasoning"].(map[string]any); ok {
				supported = true
				if list := anyStringList(nested["supported_efforts"]); len(list) > 0 {
					efforts = append(efforts, list...)
				} else {
					efforts = append(efforts, anyStringList(nested["accepted_efforts"])...)
				}
			}
		}
	}
	for _, p := range entry.SupportedParameters {
		if strings.EqualFold(p, "reasoning") || strings.EqualFold(p, "reasoning_effort") || strings.EqualFold(p, "thinking") {
			supported = true
		}
	}
	efforts = append(efforts, entry.ReasoningEfforts...)
	efforts = cleanReasoningEfforts(efforts)
	if len(efforts) == 0 {
		efforts = gatewayEfforts(entry)
	}
	// Prefer an explicit list. Otherwise use the same order as peer catalogs
	// for the per-level flags in Anthropic-style listings.
	if len(efforts) == 0 && effort != nil {
		for _, level := range []string{"low", "medium", "high", "max", "xhigh"} {
			if flag, ok := effort[level].(map[string]any); ok && flag["supported"] == true {
				efforts = append(efforts, level)
			}
		}
	}
	if len(efforts) > 0 {
		supported = true
	}
	return supported, efforts
}

// gatewayEfforts reads the OpenRouter and Vercel shapes also emitted by
// llama-swap. Prefer one ordered list so a second format cannot add levels.
func gatewayEfforts(entry ModelEntry) []string {
	var reasoning struct {
		Efforts []any `json:"supported_efforts"`
	}
	if len(entry.Reasoning) > 0 && json.Unmarshal(entry.Reasoning, &reasoning) == nil {
		if levels := cleanReasoningEfforts(anyStringList(reasoning.Efforts)); len(levels) > 0 {
			return levels
		}
	}

	var options []any
	if len(entry.ReasoningOptions) > 0 && json.Unmarshal(entry.ReasoningOptions, &options) == nil {
		for _, raw := range options {
			option, _ := raw.(map[string]any)
			if option["type"] == "effort" {
				if levels := cleanReasoningEfforts(anyStringList(option["values"])); len(levels) > 0 {
					return levels
				}
			}
		}
	}
	return nil
}

// listingNames ignores non-string elements so an optional parameter or
// effort list cannot prevent discovery of other models in the response.
type listingNames []string

func (names *listingNames) UnmarshalJSON(data []byte) error {
	var values []any
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	*names = nil
	if values != nil {
		*names = anyStringList(values)
	}
	return nil
}

func anyStringList(value any) []string {
	switch v := value.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), v...)
	}
	return nil
}

func cleanReasoningEfforts(efforts []string) []string {
	if len(efforts) == 0 {
		return nil
	}
	out := make([]string, 0, len(efforts))
	seen := make(map[string]struct{}, len(efforts))
	for _, effort := range efforts {
		effort = strings.TrimSpace(effort)
		if effort == "" {
			continue
		}
		if _, ok := seen[effort]; ok {
			continue
		}
		seen[effort] = struct{}{}
		out = append(out, effort)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ModelsResponse is an OpenAI-compatible /v1/models listing.
type ModelsResponse struct {
	Object string       `json:"object"`
	Data   []ModelEntry `json:"data"`
}

// OwnedBy returns the owner reported by the listing. Servers report it per
// entry rather than at the top level, so the first non-empty value wins.
func (m ModelsResponse) OwnedBy() string {
	for _, entry := range m.Data {
		if owner := strings.TrimSpace(entry.OwnedBy); owner != "" {
			return owner
		}
	}
	return ""
}

// Find returns the entry for modelName, or the best stand-in when the name
// does not appear. Servers are free to list a model under a path, an alias or
// a name the client never sees, so an exact miss falls back to the first
// entry that is not an adapter of another model.
func (m ModelsResponse) Find(modelName string) (ModelEntry, bool) {
	name := strings.TrimSpace(modelName)
	if name != "" {
		for _, entry := range m.Data {
			if entry.ID == name {
				return entry, true
			}
		}
	}
	for _, entry := range m.Data {
		if entry.Parent == "" {
			return entry, true
		}
	}
	if len(m.Data) > 0 {
		return m.Data[0], true
	}
	return ModelEntry{}, false
}

// Prober knows one upstream server family: how to recognise it from its model
// listing, and what else to ask it.
type Prober interface {
	// Name identifies the prober in log and error messages.
	Name() string

	// Upstream names the server family behind a matching listing, and is
	// stored in Info.Upstream. One prober can cover several families.
	Upstream(models ModelsResponse) hint.Upstream

	// Matches reports whether the listing came from this family.
	Matches(models ModelsResponse) bool

	// Probe maps the server's answers onto capabilities. It may issue more
	// requests through c. Fields the server cannot report are left unset.
	Probe(ctx context.Context, c *Client, models ModelsResponse, modelName string) (config.ModelCapConfig, error)
}

// defaultProbers is the registry Detect consults, in order.
func defaultProbers() []Prober {
	return []Prober{
		llamaServerProber{}, halogenProber{}, hipfireProber{}, fastFlowLMProber{},
		tensorFoldProber{}, crucibleProber{}, defaultProber{},
	}
}

// Detect identifies the upstream behind c and returns what it reports about
// modelName. modelName is the name the upstream knows the model by, which is
// useModelName when set and the llama-swap model ID otherwise; it only matters
// for servers that list more than one model.
//
// It returns ErrUnsupportedUpstream when no prober recognises the server.
func Detect(ctx context.Context, c *Client, modelName string) (Info, error) {
	var models ModelsResponse
	if err := c.GetJSON(ctx, "/v1/models", &models); err != nil {
		return Info{}, fmt.Errorf("capcompat: reading model list: %w", err)
	}

	for _, prober := range defaultProbers() {
		if !prober.Matches(models) {
			continue
		}
		caps, err := prober.Probe(ctx, c, models, modelName)
		if err != nil {
			return Info{}, fmt.Errorf("capcompat: probing %s: %w", prober.Name(), err)
		}
		if err := caps.Validate(); err != nil {
			return Info{}, fmt.Errorf("capcompat: %s reported invalid capabilities: %w", prober.Name(), err)
		}
		return Info{
			Upstream:     prober.Upstream(models),
			Capabilities: caps,
			DetectedAt:   time.Now(),
		}, nil
	}

	owner := models.OwnedBy()
	if owner == "" {
		owner = "unknown"
	}
	return Info{}, fmt.Errorf("%w (owned_by %q)", ErrUnsupportedUpstream, owner)
}

// Client performs GET requests against one upstream server.
type Client struct {
	base       *url.URL
	httpClient *http.Client
	headers    http.Header
	logger     *logmon.Monitor
}

// maxResponseBytes caps how much of an upstream response is read. /props
// carries a full chat template and is comfortably under this; anything
// larger is not a response this package knows how to use.
const maxResponseBytes = 8 << 20

// NewClient returns a Client for base, honouring the model's proxy timeouts.
// A zero timeout in the config means no timeout, matching the rest of
// llama-swap, but the overall request deadline still comes from the context.
// logger receives the warnings a probe logs when a field it reads is
// missing or of the wrong type; nil is fine, the probe just stays quiet.
func NewClient(base *url.URL, timeouts config.TimeoutsConfig, logger *logmon.Monitor) *Client {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		// Same dialer settings the model's own reverse proxy transport uses,
		// so a probe respects timeouts.connect instead of hanging on a dial
		// until the probe deadline.
		DialContext: (&net.Dialer{
			Timeout:   time.Duration(timeouts.Connect) * time.Second,
			KeepAlive: time.Duration(timeouts.KeepAlive) * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   time.Duration(timeouts.TLSHandshake) * time.Second,
		ResponseHeaderTimeout: time.Duration(timeouts.ResponseHeader) * time.Second,
		ExpectContinueTimeout: time.Duration(timeouts.ExpectContinue) * time.Second,
		IdleConnTimeout:       time.Duration(timeouts.IdleConn) * time.Second,
	}
	return &Client{
		base:       base,
		httpClient: &http.Client{Transport: transport},
		headers:    http.Header{},
		logger:     logger,
	}
}

// SetHeader sets a header sent with every request, such as an API key.
func (c *Client) SetHeader(key, value string) {
	if c == nil || value == "" {
		return
	}
	c.headers.Set(key, value)
}

// Warnf logs a warning about this upstream's answers. The probe continues
// with the degraded value; the warning exists so a skipped field is visible
// in the proxy log.
func (c *Client) Warnf(format string, args ...any) {
	if c == nil || c.logger == nil {
		return
	}
	c.logger.Warnf(format, args...)
}

// GetBody fetches path relative to the client's base URL and returns the
// response body. A non-2xx response is an error carrying the status.
func (c *Client) GetBody(ctx context.Context, path string) ([]byte, error) {
	target := c.base.JoinPath(path)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("building %s request: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	for key, values := range c.headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("requesting %s: %w", path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("requesting %s: upstream returned %s", path, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return body, nil
}

// GetJSON fetches path relative to the client's base URL and decodes the
// body into v. A non-2xx response is an error carrying the status.
func (c *Client) GetJSON(ctx context.Context, path string, v any) error {
	body, err := c.GetBody(ctx, path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}
