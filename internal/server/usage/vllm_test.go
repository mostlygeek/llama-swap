package usage

import (
	"math"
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

func TestUsage_VLLM_SpeculativeMeanLengths(t *testing.T) {
	// 1CatRT reports the means directly; they must be taken as-is. The
	// reported values deliberately differ from the counter-per-step
	// values (12/4=3.0, 7/4=1.75) so a regression that prefers derivation
	// over the reported means cannot pass.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_spec_steps":4,"num_draft_tokens":12,"num_accepted_draft_tokens":7,"mean_draft_length":2.5,"mean_accept_length":1.5}}}`)
	assert.Equal(t, 2.5, u.Tokens.DraftMeanLength)
	assert.Equal(t, 1.5, u.Tokens.DraftAccMeanLength)
}

func TestUsage_VLLM_SpeculativeMeanLengthsReportedZero(t *testing.T) {
	// An explicitly reported 0 mean (nothing accepted) is a measured
	// value, not the unknown sentinel, even with no num_spec_steps to
	// derive from.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_draft_tokens":12,"num_accepted_draft_tokens":0,"mean_draft_length":3.0,"mean_accept_length":0}}}`)
	assert.Equal(t, 12, u.Tokens.DraftTokens)
	assert.Equal(t, 0, u.Tokens.DraftAccTokens)
	assert.Equal(t, 3.0, u.Tokens.DraftMeanLength)
	assert.Equal(t, 0.0, u.Tokens.DraftAccMeanLength, "reported zero mean stays 0, not -1")
}

func TestUsage_VLLM_SpeculativeMeanLengthsDerived(t *testing.T) {
	// Upstreams without the mean fields (older 1Cat-vLLM) still get means
	// derived from num_spec_steps.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_spec_steps":3,"num_draft_tokens":10,"num_accepted_draft_tokens":4}}}`)
	assert.InDelta(t, 10.0/3.0, u.Tokens.DraftMeanLength, 1e-9)
	assert.InDelta(t, 4.0/3.0, u.Tokens.DraftAccMeanLength, 1e-9)
}

func TestUsage_VLLM_SpeculativeMeanLengthsNeedSteps(t *testing.T) {
	// No step count means no derived means, even with both counters
	// present; the counters themselves are still recorded.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_draft_tokens":20,"num_accepted_draft_tokens":14}}}`)
	assert.Equal(t, 20, u.Tokens.DraftTokens)
	assert.Equal(t, -1.0, u.Tokens.DraftMeanLength)
	assert.Equal(t, -1.0, u.Tokens.DraftAccMeanLength)
}

func TestUsage_VLLM_SpeculativeMeanLengthsWithoutSteps(t *testing.T) {
	// Reported means are read independently of the step count: with no
	// num_spec_steps they are still returned, not the unknown sentinel.
	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_draft_tokens":12,"num_accepted_draft_tokens":7,"mean_draft_length":3.0,"mean_accept_length":1.75}}}`)
	assert.Equal(t, 12, u.Tokens.DraftTokens)
	assert.Equal(t, 7, u.Tokens.DraftAccTokens)
	assert.Equal(t, 3.0, u.Tokens.DraftMeanLength)
	assert.Equal(t, 1.75, u.Tokens.DraftAccMeanLength)
}

func TestUsage_VLLM_SpeculativeMeanLengthsNonFinite(t *testing.T) {
	// JSON cannot spell NaN, but an overflowing exponent parses as +Inf.
	// Non-finite means must not reach the SQLite column: they become the
	// unknown sentinel, and a step count still allows derivation.
	assert.Equal(t, -1.0, measuredMean(math.NaN()))
	assert.Equal(t, -1.0, measuredMean(math.Inf(1)))
	assert.Equal(t, -1.0, measuredMean(math.Inf(-1)))
	assert.Equal(t, 2.5, measuredMean(2.5))

	u := parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_draft_tokens":10,"num_accepted_draft_tokens":4,"mean_draft_length":1e400,"mean_accept_length":1e400}}}`)
	assert.Equal(t, -1.0, u.Tokens.DraftMeanLength, "+Inf mean without steps stays unknown")
	assert.Equal(t, -1.0, u.Tokens.DraftAccMeanLength)

	u = parseUsageJSON(t, hint.VLLM, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":42,"completion_tokens":128},"metrics":{"speculative_decoding":{"num_spec_steps":5,"num_draft_tokens":10,"num_accepted_draft_tokens":4,"mean_draft_length":1e400,"mean_accept_length":1e400}}}`)
	assert.InDelta(t, 2.0, u.Tokens.DraftMeanLength, 1e-9, "+Inf mean falls back to counter/steps")
	assert.InDelta(t, 0.8, u.Tokens.DraftAccMeanLength, 1e-9)
}
