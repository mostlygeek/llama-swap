package usage

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
)

// These fixtures come from Crucible 0.46.8 serving nemochonk. The non-streaming
// fixture keeps only the response's usage and timings; the stream is trimmed to
// its finish-reason and usage chunks. The synthetic body below covers Crucible's
// omitted draft counters.

func TestUsage_Crucible_ChatCompletion(t *testing.T) {
	u := parseUsageFixture(t, hint.Crucible, "/v1/chat/completions", "crucible/chat_completion.json")
	assert.True(t, u.Found)
	assert.Equal(t, 27, u.Tokens.InputTokens, "prompt_n + cache_n")
	assert.Equal(t, 127, u.Tokens.OutputTokens)
	assert.Equal(t, 0, u.Tokens.CachedTokens)
	assert.Equal(t, 123, u.Tokens.ReasoningTokens)
	assert.Equal(t, 127.33765525336881, u.Tokens.PromptPerSecond)
	assert.Equal(t, 85.20511442265075, u.Tokens.TokensPerSecond)
	assert.Equal(t, 119, u.Tokens.DraftTokens)
	assert.Equal(t, 81, u.Tokens.DraftAccTokens)
	assert.Equal(t, 45, u.Tokens.DraftRounds)
	assert.Equal(t, 212, u.Tokens.PromptMs)
	assert.Equal(t, 1490, u.Tokens.DecodeMs)
	assert.Equal(t, -1, u.Tokens.QueueMs)
	assert.Equal(t, -1, u.Tokens.CacheRestoreMs)
	assert.Equal(t, 1702, u.DurationMs, "prompt_ms + predicted_ms")
}

func TestUsage_Crucible_ChatCompletionStream(t *testing.T) {
	u := parseUsageFixture(t, hint.Crucible, "/v1/chat/completions", "crucible/chat_completion_stream.sse")
	assert.True(t, u.Found)
	assert.Equal(t, 92144, u.Tokens.InputTokens, "prompt_n + cache_n")
	assert.Equal(t, 248, u.Tokens.OutputTokens)
	assert.Equal(t, 88612, u.Tokens.CachedTokens)
	assert.Equal(t, 57, u.Tokens.ReasoningTokens)
	assert.Equal(t, 834.557918497164, u.Tokens.PromptPerSecond)
	assert.Equal(t, 68.46555156858915, u.Tokens.TokensPerSecond)
	assert.Equal(t, 233, u.Tokens.DraftTokens)
	assert.Equal(t, 156, u.Tokens.DraftAccTokens)
	assert.Equal(t, 91, u.Tokens.DraftRounds)
	assert.Equal(t, 4232, u.Tokens.PromptMs)
	assert.Equal(t, 3622, u.Tokens.DecodeMs)
	assert.Equal(t, -1, u.Tokens.QueueMs)
	assert.Equal(t, -1, u.Tokens.CacheRestoreMs)
	assert.Equal(t, 7854, u.DurationMs, "prompt_ms + predicted_ms")
}

func TestUsage_Crucible_DraftRoundsAbsent(t *testing.T) {
	u := parseUsageJSON(t, hint.Crucible, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":10,"completion_tokens":5},"timings":{"prompt_n":10,"predicted_n":5}}`)
	assert.Equal(t, -1, u.Tokens.DraftTokens)
	assert.Equal(t, -1, u.Tokens.DraftAccTokens)
	assert.Equal(t, -1, u.Tokens.DraftRounds, "Crucible omits all three when no verification round runs")
}
