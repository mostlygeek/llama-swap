// Package usage reads token usage from inference server responses and
// normalizes it to store.TokenMetrics. Each upstream has an extractor in
// <upstream>.go; Extract picks one from the request's hint.Upstream. See
// docs/development/upstream-compat.md.
package usage

import (
	"bytes"
	"fmt"
	"mime"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/tidwall/gjson"
)

// Usage is the normalized usage record every extractor produces. Token
// fields the upstream did not report are -1 (see store.TokenMetrics).
type Usage struct {
	// Found reports whether the response carried any usage data at all.
	Found      bool
	Tokens     store.TokenMetrics
	DurationMs int

	// inputReported records whether the raw input/prompt count was
	// present in the usage block, before normalization. InputTokens
	// alone cannot answer this: Anthropic fills a missing input count
	// from cache counts, and a reported zero count is a real 0, not -1.
	inputReported bool
}

// usageExtractor knows how one kind of upstream reports usage. Each
// implementation lives in its own <upstream>.go file.
type usageExtractor interface {
	// newParser returns per-request state. path is the endpoint path the
	// middleware meters, e.g. /v1/chat/completions or /infill. start is when
	// the request began, used for wall-clock duration.
	newParser(path string, start time.Time) usageParser
}

// usageParser is fed every JSON event of one response: each SSE data: line,
// or the whole body once for a non-streaming response.
type usageParser interface {
	event(ev gjson.Result)
	// usage is called after the last event.
	usage() Usage
}

// extractorFor returns the extractor for u. Unknown upstreams, generic
// OpenAI-compatible servers (any local server capcompat could not name,
// which may still add timings or rates), and upstreams that pass through
// another server's format (llama-swap peers) use auto, which reads every
// format llama-swap knows.
func extractorFor(u hint.Upstream) usageExtractor {
	switch u {
	case hint.LlamaServer:
		return llamaServerExtractor{}
	case hint.Gufo:
		return gufoExtractor{}
	case hint.Crucible:
		return crucibleExtractor{}
	case hint.VLLM:
		return vllmExtractor{}
	case hint.TabbyAPI:
		return tabbyAPIExtractor{}
	case hint.OMLX:
		return omlxExtractor{}
	case hint.TensorFold:
		return tensorFoldExtractor{}
	case hint.Kyojin:
		return kyojinExtractor{}
	case hint.Radiance:
		return radianceExtractor{}
	case hint.Halogen:
		return halogenExtractor{}
	case hint.Hipfire:
		return hipfireExtractor{}
	case hint.FastFlowLM:
		return fastFlowLMExtractor{}
	case hint.OpenAI, hint.Anthropic, hint.OpenRouter:
		return apiExtractor{}
	default:
		return autoExtractor{}
	}
}

// Extract runs a decoded (already decompressed) response body through
// the extractor for u. A server-sent event stream is fed one data: line at a
// time; anything else is parsed as one JSON document.
func Extract(u hint.Upstream, path, contentType string, body []byte, start time.Time) (Usage, error) {
	// Missing Content-Type retains compatibility with servers that omit it.
	// Explicit binary/text responses carry no JSON token usage.
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if contentType != "" && mediaType != "application/json" &&
		!strings.HasSuffix(mediaType, "+json") && mediaType != "text/event-stream" {
		return Usage{}, nil
	}
	p := extractorFor(u).newParser(path, start)

	if mediaType == "text/event-stream" {
		forEachSSEData(body, func(data []byte) {
			if gjson.ValidBytes(data) {
				p.event(gjson.ParseBytes(data))
			}
		})
		usage := p.usage()
		if !usage.Found {
			return Usage{}, fmt.Errorf("no valid JSON data found in stream")
		}
		return usage, nil
	}

	if !gjson.ValidBytes(body) {
		return Usage{}, fmt.Errorf("invalid JSON in response body")
	}
	parsed := gjson.ParseBytes(body)
	p.event(parsed)
	usage := p.usage()
	// A non-streaming response with a usage object counts as reported even
	// when it names no token field the extractor recognizes.
	if !usage.Found && parsed.Get("usage").Exists() {
		usage.Found = true
	}
	return usage, nil
}

// forEachSSEData calls fn with the payload of every non-empty data: line in
// an event stream, skipping the [DONE] terminator.
func forEachSSEData(body []byte, fn func(data []byte)) {
	prefix := []byte("data:")
	for offset := 0; offset < len(body); {
		nl := bytes.IndexByte(body[offset:], '\n')
		var line []byte
		if nl == -1 {
			line = body[offset:]
			offset = len(body)
		} else {
			line = body[offset : offset+nl]
			offset += nl + 1
		}

		line = bytes.TrimSpace(line)
		if len(line) == 0 || !bytes.HasPrefix(line, prefix) {
			continue
		}
		data := bytes.TrimSpace(line[len(prefix):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		fn(data)
	}
}

// apiUsage holds the token counts read from an API usage block. Each wire
// format has its own reader (openai.go, anthropic.go); servers
// add their own fields on top.
type apiUsage struct {
	input, output     int
	cached, reasoning int // -1 when not reported
	found             bool
	// inputReported is set by the readers when an input/prompt count was
	// present in the usage block, zero included; it flows into Usage so
	// rate fallbacks can tell a reported zero from a missing count.
	inputReported bool
	// inputExcludesCache is set by formats (Anthropic) whose input count
	// leaves out cache reads and writes; cacheWrite is the cache write
	// count. toUsage adds both back so input is always the whole prompt.
	inputExcludesCache bool
	cacheWrite         int
}

func newAPIUsage() apiUsage { return apiUsage{cached: -1, reasoning: -1} }

// apiReader reads the usage block of one wire format from an event into u.
// Streams report usage across several events, so a reader keeps earlier
// values unless the event carries a new non-zero count.
type apiReader func(ev gjson.Result, u *apiUsage)

// apiReaderFor picks the wire format from the endpoint path. The Anthropic
// Messages API (/v1/messages, or /v/messages without the version) has its
// own usage shape; every other metered endpoint uses OpenAI's.
func apiReaderFor(path string) apiReader {
	if strings.HasSuffix(path, "/messages") {
		return readAnthropicUsage
	}
	return readOpenAIUsage
}

// toUsage turns the counts into a Usage with every server-reported field
// (rates, draft counts) unknown and the duration measured from start.
func (a apiUsage) toUsage(start time.Time) Usage {
	input := a.input
	if a.inputExcludesCache {
		input += max(a.cached, 0) + a.cacheWrite
	}
	return Usage{
		Found: a.found,
		Tokens: store.TokenMetrics{
			InputTokens:     input,
			OutputTokens:    a.output,
			CachedTokens:    a.cached,
			ReasoningTokens: a.reasoning,
			PromptPerSecond: -1,
			TokensPerSecond: -1,
			DraftTokens:     -1,
			DraftAccTokens:  -1,
			DraftRounds:     -1,
			PromptMs:        -1,
			DecodeMs:        -1,
			QueueMs:         -1,
			CacheRestoreMs:  -1,
		},
		DurationMs:    int(time.Since(start).Milliseconds()),
		inputReported: a.inputReported,
	}
}

// setCount stores v in dst when it is a non-zero number and reports whether
// the field was present at all.
func setCount(dst *int, v gjson.Result) bool {
	if !v.Exists() {
		return false
	}
	if n := int(v.Int()); n > 0 {
		*dst = n
	}
	return true
}

// setReported stores v in dst when it is a number, zero included. Used for
// counts where 0 is a real answer (cached, reasoning).
func setReported(dst *int, v gjson.Result) bool {
	if v.Type != gjson.Number {
		return false
	}
	*dst = int(v.Int())
	return true
}

// apiExtractor reads only the API usage block. It serves hosted APIs
// (OpenAI, Anthropic, OpenRouter), which add nothing to it.
type apiExtractor struct{}

func (apiExtractor) newParser(path string, start time.Time) usageParser {
	return &apiParser{start: start, read: apiReaderFor(path), api: newAPIUsage()}
}

type apiParser struct {
	start time.Time
	read  apiReader
	api   apiUsage
}

func (p *apiParser) event(ev gjson.Result) { p.read(ev, &p.api) }
func (p *apiParser) usage() Usage          { return p.api.toUsage(p.start) }
