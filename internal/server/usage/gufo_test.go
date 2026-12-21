package usage

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
)

// Both fixtures are verbatim curl captures from a running Gufo instance
// (model reasoner-fast, 2026-12-01): chat_completion_draft_stream.sse is
// a streaming response with stream_options.include_usage, and
// chat_completion_draft.json the non-streaming form, both with
// speculative decoding on. The synthetic bodies below follow the same
// field shapes.

func TestUsage_Gufo_ChatCompletionStream(t *testing.T) {
	u := parseUsageFixture(t, hint.Gufo, "/v1/chat/completions", "gufo/chat_completion_draft_stream.sse")
	assert.True(t, u.Found)
	assert.Equal(t, 55, u.Tokens.InputTokens, "prompt_n 7 + cache_n 48")
	assert.Equal(t, 48, u.Tokens.CachedTokens)
	assert.Equal(t, 23, u.Tokens.OutputTokens)
	assert.Equal(t, 19, u.Tokens.ReasoningTokens)
	assert.Equal(t, 86.73361097175223, u.Tokens.PromptPerSecond)
	assert.Equal(t, 44.35844058550141, u.Tokens.TokensPerSecond)
	assert.Equal(t, 23, u.Tokens.DraftTokens, "timings.draft_n; usage draft_tokens agrees")
	assert.Equal(t, 12, u.Tokens.DraftAccTokens)
	assert.Equal(t, 11, u.Tokens.DraftRounds, "timings.draft_rounds; usage.gufo agrees")
	assert.Equal(t, 80, u.Tokens.PromptMs, "timings.prompt_ms 80.70689")
	assert.Equal(t, 518, u.Tokens.DecodeMs, "timings.predicted_ms 518.503349")
	assert.Equal(t, 59, u.Tokens.QueueMs, "gufo.queue_ms 59.041982")
	assert.Equal(t, 55, u.Tokens.CacheRestoreMs, "timings.cache_restore_ms 55.24065; disk reuse of 48 tokens")
	assert.Equal(t, 599, u.DurationMs, "prompt_ms 80.70689 + predicted_ms 518.503349")
}

func TestUsage_Gufo_ChatCompletion(t *testing.T) {
	u := parseUsageFixture(t, hint.Gufo, "/v1/chat/completions", "gufo/chat_completion_draft.json")
	assert.True(t, u.Found)
	assert.Equal(t, 18, u.Tokens.InputTokens)
	assert.Equal(t, 3, u.Tokens.OutputTokens)
	assert.Equal(t, 0, u.Tokens.CachedTokens)
	assert.Equal(t, 0, u.Tokens.ReasoningTokens)
	assert.Equal(t, 155.74782682461435, u.Tokens.PromptPerSecond)
	assert.Equal(t, 32.2133326667321, u.Tokens.TokensPerSecond)
	assert.Equal(t, 4, u.Tokens.DraftTokens, "timings.draft_n 4")
	assert.Equal(t, 1, u.Tokens.DraftAccTokens, "timings.draft_n_accepted 1")
	assert.Equal(t, 2, u.Tokens.DraftRounds, "timings.draft_rounds 2")
	assert.Equal(t, 115, u.Tokens.PromptMs, "timings.prompt_ms 115.571436")
	assert.Equal(t, 93, u.Tokens.DecodeMs, "timings.predicted_ms 93.129141")
	assert.Equal(t, 1, u.Tokens.QueueMs, "gufo.queue_ms 1.848281")
	assert.Equal(t, 0, u.Tokens.CacheRestoreMs, "timings.cache_restore_ms 0 (cold cache)")
	assert.Equal(t, 208, u.DurationMs, "prompt_ms 115.571436 + predicted_ms 93.129141")
}

// Negative fractional waits must stay unknown (-1), not truncate to a
// real-looking zero.
func TestUsage_Gufo_NegativeWaitTimings(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":10,"completion_tokens":5,`+
			`"gufo":{"queue_ms":-0.5,"cache_restore_ms":-0.7}}}`)
	assert.Equal(t, -1, u.Tokens.QueueMs)
	assert.Equal(t, -1, u.Tokens.CacheRestoreMs)
}

// Without a timings block the usage block copies still apply:
// draft_tokens / draft_tokens_accepted and gufo.draft_rounds.
func TestUsage_Gufo_UsageBlockFillsWhenTimingsAbsent(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":100,"completion_tokens":10,`+
			`"draft_tokens":80,"draft_tokens_accepted":40,`+
			`"gufo":{"draft_rounds":12}}}`)
	assert.Equal(t, 80, u.Tokens.DraftTokens)
	assert.Equal(t, 40, u.Tokens.DraftAccTokens)
	assert.Equal(t, 12, u.Tokens.DraftRounds)
}

// The timings block is the precise source: its counters and round count
// win over the equal-valued usage block copies.
func TestUsage_Gufo_TimingsWinOverUsageCopies(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":100,"completion_tokens":50,`+
			`"draft_tokens":80,"draft_tokens_accepted":40,`+
			`"gufo":{"draft_rounds":99}},`+
			`"timings":{"prompt_n":20,"predicted_n":50,"draft_rounds":7,`+
			`"draft_n":30,"draft_n_accepted":12}}`)
	assert.Equal(t, 30, u.Tokens.DraftTokens)
	assert.Equal(t, 12, u.Tokens.DraftAccTokens)
	assert.Equal(t, 7, u.Tokens.DraftRounds)
}

// A timings block without draft_rounds still takes the count from the
// nested gufo object.
func TestUsage_Gufo_RoundsFromGufoObject(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"draft_tokens":80,"draft_tokens_accepted":40,`+
			`"gufo":{"draft_rounds":549}},`+
			`"timings":{"prompt_n":20,"predicted_n":50,"draft_n":30,"draft_n_accepted":12}}`)
	assert.Equal(t, 30, u.Tokens.DraftTokens)
	assert.Equal(t, 12, u.Tokens.DraftAccTokens)
	assert.Equal(t, 549, u.Tokens.DraftRounds)
}

// queue_ms exists only in the gufo object and cache_restore_ms has a copy
// there too; with no timings block the copies fill in.
func TestUsage_Gufo_WaitFieldsFromGufoObject(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":100,"completion_tokens":10,`+
			`"gufo":{"queue_ms":59.041982,"cache_restore_ms":55.24065}}}`)
	assert.Equal(t, 59, u.Tokens.QueueMs)
	assert.Equal(t, 55, u.Tokens.CacheRestoreMs)
}

func TestUsage_Gufo_TimingsRestoreWinsOverGufoCopy(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"gufo":{"cache_restore_ms":99}},`+
			`"timings":{"prompt_n":20,"predicted_n":50,"cache_restore_ms":7.5}}`)
	assert.Equal(t, 7, u.Tokens.CacheRestoreMs)
	assert.Equal(t, -1, u.Tokens.QueueMs, "no gufo object: queue stays unknown")
}

func TestUsage_Gufo_RoundsAbsentStaysUnknown(t *testing.T) {
	// Vanilla llama-server timings inside a gufo-hinted route: the token
	// counters apply, the round count stays unknown.
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"timings":{"prompt_n":20,"predicted_n":50,"draft_n":30,"draft_n_accepted":12}}`)
	assert.Equal(t, 30, u.Tokens.DraftTokens)
	assert.Equal(t, 12, u.Tokens.DraftAccTokens)
	assert.Equal(t, -1, u.Tokens.DraftRounds)
}

func TestUsage_Gufo_RoundsNonNumberIgnored(t *testing.T) {
	// Neither the timings field nor the gufo object copy may be a string.
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"usage":{"draft_tokens":8,"draft_tokens_accepted":4,`+
			`"gufo":{"draft_rounds":"12"}},`+
			`"timings":{"prompt_n":20,"predicted_n":50,"draft_rounds":"209"}}`)
	assert.Equal(t, -1, u.Tokens.DraftRounds)
	assert.Equal(t, 8, u.Tokens.DraftTokens, "counters are unaffected by the bad round field")
}

// applyGufoTimings reports rounds on its own; a fork that counts rounds
// without the token counters still gets the round count.
func TestUsage_Gufo_RoundsWithoutTokenCounters(t *testing.T) {
	u := parseUsageJSON(t, hint.Gufo, "/v1/chat/completions",
		`{"timings":{"prompt_n":20,"predicted_n":50,"draft_rounds":27}}`)
	assert.Equal(t, -1, u.Tokens.DraftTokens)
	assert.Equal(t, -1, u.Tokens.DraftAccTokens)
	assert.Equal(t, 27, u.Tokens.DraftRounds)
}
