package usage

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
)

func TestUsage_VLLM_ChatCompletion(t *testing.T) {
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion.json")
	assert.Equal(t, 42, u.Tokens.InputTokens)
	assert.Equal(t, 128, u.Tokens.OutputTokens)
	assert.Equal(t, 20, u.Tokens.CachedTokens)
	// The prompt rate counts only uncached tokens over the time to first
	// token, which excludes time spent queued.
	assert.InDelta(t, float64(42-20)/(85.2/1000), u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 1000/9.1, u.Tokens.TokensPerSecond, 1e-9, "1000 / mean_itl_ms")
}

func TestUsage_VLLM_ChatCompletionStream(t *testing.T) {
	// Captured from vLLM 0.29.1; the metrics object is only on the final
	// streamed chunk, next to usage.
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_stream.sse")
	assert.True(t, u.Found)
	assert.Equal(t, 42, u.Tokens.InputTokens)
	assert.Equal(t, 227, u.Tokens.OutputTokens)
	assert.Equal(t, 0, u.Tokens.CachedTokens, "reported, nothing cached")
	assert.InDelta(t, 42/(136.54924900038168/1000), u.Tokens.PromptPerSecond, 1e-9, "all 42 prompt tokens over time to first token")
	assert.InDelta(t, 1000/5.561512570794202, u.Tokens.TokensPerSecond, 1e-9, "1000 / mean_itl_ms")
	assert.Equal(t, -1, u.Tokens.DraftTokens)
}

func TestUsage_VLLM_QueueTimeNotSubtractedFromTTFT(t *testing.T) {
	// vLLM measures time_to_first_token_ms from when the request was
	// scheduled. The queue time is already outside that duration.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":132183,"completion_tokens":1,`+
			`"prompt_tokens_details":{"cached_tokens":1280}},`+
			`"metrics":{"time_to_first_token_ms":34287.6,"queue_time_ms":27400.7}}`)
	assert.InDelta(t, 130903/34.2876, u.Tokens.PromptPerSecond, 1e-9, "uncached tokens over time to first token")
}

func TestUsage_VLLM_SpeculativeDecoding(t *testing.T) {
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_spec_decode_stream.sse")
	assert.Equal(t, 20, u.Tokens.DraftTokens)
	assert.Equal(t, 14, u.Tokens.DraftAccTokens)
}

func TestUsage_VLLM_ReasoningTokens(t *testing.T) {
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_reasoning_stream.sse")
	assert.Equal(t, 8, u.Tokens.OutputTokens)
	assert.Equal(t, 6, u.Tokens.ReasoningTokens)
}

func TestUsage_VLLM_SpeculativeDecodingNeedsBothCounters(t *testing.T) {
	// Half a speculative_decoding object must not produce an acceptance rate.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_draft_tokens":20}}}`)
	assert.Equal(t, -1, u.Tokens.DraftTokens)
	assert.Equal(t, -1, u.Tokens.DraftAccTokens)
}

func TestUsage_VLLM_OneCatTimingsStream(t *testing.T) {
	// Captured from 1Cat-vLLM (a vLLM fork); it has no top-level metrics
	// object, only usage.timings with phase durations in seconds.
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_1cat_stream.sse")
	assert.True(t, u.Found)
	assert.Equal(t, 42, u.Tokens.InputTokens)
	assert.Equal(t, 96, u.Tokens.OutputTokens)
	assert.Equal(t, 42, u.Tokens.CachedTokens)
	// Fully cached prompt: nothing to prefill from scratch.
	assert.InDelta(t, 0, u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 96/8.79, u.Tokens.TokensPerSecond, 1e-9, "output tokens over decode_s")
}

func TestUsage_VLLM_OneCatTimingsNonStream(t *testing.T) {
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_1cat.json")
	assert.Equal(t, 42, u.Tokens.InputTokens)
	assert.Equal(t, 16, u.Tokens.OutputTokens)
	assert.InDelta(t, 0, u.Tokens.PromptPerSecond, 1e-9)
	assert.InDelta(t, 16/0.036, u.Tokens.TokensPerSecond, 1e-9)
}

func TestUsage_VLLM_OneCatTimingsWithoutPromptCount(t *testing.T) {
	// No prompt_tokens: the prompt rate stays unknown rather than becoming
	// a real 0 (or negative) from the prefill duration. Presence is tracked
	// separately from the value, so normalization must not turn a missing
	// count into a reported one.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"completion_tokens":16,`+
			`"timings":{"prefill_s":0.193,"decode_s":8.79}}}`)
	assert.Equal(t, -1.0, u.Tokens.PromptPerSecond, "prompt count not reported")
	assert.InDelta(t, 16/8.79, u.Tokens.TokensPerSecond, 1e-9, "decode_s is still applied")
}

func TestUsage_VLLM_OneCatTimingsZeroPromptCount(t *testing.T) {
	// An explicitly reported zero prompt count is a real answer, so the
	// fallback fills a real 0 rate rather than leaving it unknown.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":0,"completion_tokens":16,`+
			`"timings":{"prefill_s":0.193,"decode_s":8.79}}}`)
	assert.Equal(t, 0.0, u.Tokens.PromptPerSecond, "reported zero count is a real 0 rate")
	assert.InDelta(t, 16/8.79, u.Tokens.TokensPerSecond, 1e-9)
}

func TestUsage_VLLM_OneCatTimingsMessagesCacheOnlyCount(t *testing.T) {
	// /v1/messages shape: cache_read_input_tokens is present but
	// input_tokens is not. Normalization fills InputTokens from the cache
	// count; the prompt rate must stay unknown because the input count was
	// never reported.
	u := parseUsageJSON(t, hint.VLLM, "/v1/messages",
		`{"usage":{"cache_read_input_tokens":10,"output_tokens":5,`+
			`"timings":{"prefill_s":1.0,"decode_s":2.0}}}`)
	assert.Equal(t, 10, u.Tokens.InputTokens, "input filled from cache counts")
	assert.Equal(t, -1.0, u.Tokens.PromptPerSecond, "input count not reported")
	assert.InDelta(t, 5/2.0, u.Tokens.TokensPerSecond, 1e-9, "decode_s is still applied")
}

func TestUsage_VLLM_MetricsBeatOneCatTimings(t *testing.T) {
	// A vLLM top-level metrics object is more precise and keeps precedence
	// over the 1Cat-vLLM usage.timings fallback.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":96,`+
			`"prompt_tokens_details":{"cached_tokens":42},`+
			`"timings":{"prefill_s":0.193,"decode_s":8.79}},`+
			`"metrics":{"time_to_first_token_ms":136.5,"mean_itl_ms":5.56}}`)
	assert.InDelta(t, (42-42)/(136.5/1000), u.Tokens.PromptPerSecond, 1e-9, "metrics prefill time")
	assert.InDelta(t, 1000/5.56, u.Tokens.TokensPerSecond, 1e-9, "metrics ITL")
}

func TestUsage_VLLM_IgnoresTimings(t *testing.T) {
	u := parseUsageFixture(t, hint.VLLM, "/v1/chat/completions", "llama-server/chat_completion.json")
	assert.Equal(t, 28, u.Tokens.InputTokens, "usage block is still read")
	assert.Equal(t, -1, u.Tokens.CachedTokens, "cache_n is llama-server's")
	assert.Equal(t, -1.0, u.Tokens.TokensPerSecond)
}
