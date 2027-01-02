package usage

import (
	"testing"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
)

// The auto extractor reads every server's fields. These tests cover the
// order it applies them in when more than one appears.

func TestUsage_Auto_ReadsEachServer(t *testing.T) {
	// Every server's fixture gives the same result through auto as through
	// its own extractor.
	tests := []struct {
		upstream hint.Upstream
		path     string
		file     string
	}{
		{hint.OpenAI, "/v1/chat/completions", "openai/chat_completion.json"},
		{hint.OpenAI, "/v1/responses", "openai/responses_stream.sse"},
		{hint.Anthropic, "/v1/messages", "anthropic/message_stream.sse"},
		{hint.FastFlowLM, "/v1/chat/completions", "fastflowlm/chat_completion.json"},
		{hint.LlamaServer, "/v1/chat/completions", "llama-server/chat_completion.json"},
		{hint.LlamaServer, "/infill", "llama-server/infill.json"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion.json"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_spec_decode_stream.sse"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_1cat.json"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_1cat_stream.sse"},
		{hint.TabbyAPI, "/v1/chat/completions", "tabbyapi/chat_completion_stream.sse"},
		{hint.OMLX, "/v1/chat/completions", "omlx/chat_completion.json"},
		{hint.TensorFold, "/v1/chat/completions", "tensorfold/chat_completion.json"},
		{hint.TensorFold, "/v1/chat/completions", "tensorfold/chat_completion_stream.sse"},
		{hint.TensorFold, "/v1/chat/completions", "tensorfold/chat_completion_stream_v2.sse"},
		{hint.Kyojin, "/v1/chat/completions", "kyojin/chat_completion_stream.sse"},
		{hint.Radiance, "/v1/chat/completions", "radiance/chat_completion_stream.sse"},
		{hint.Halogen, "/v1/chat/completions", "halogen/chat_completion_stream.sse"},
		{hint.Radiance, "/v1/messages", "radiance/messages_stream.sse"},
		{hint.Radiance, "/v1/responses", "radiance/responses_stream.sse"},
		{hint.OpenAI, "/v1/chat/completions", "openai/chat_completion_reasoning.json"},
		{hint.OpenAI, "/v1/chat/completions", "openai/chat_completion_stream.sse"},
		{hint.OpenAI, "/v1/embeddings", "openai/embeddings.json"},
		{hint.OpenAI, "/v1/responses", "openai/responses.json"},
		{hint.Anthropic, "/v1/messages", "anthropic/message.json"},
		{hint.LlamaServer, "/v1/chat/completions", "llama-server/chat_completion_draft.json"},
		{hint.LlamaServer, "/v1/chat/completions", "llama-server/chat_completion_stream.sse"},
		{hint.TabbyAPI, "/v1/chat/completions", "tabbyapi/chat_completion.json"},
		{hint.OMLX, "/v1/chat/completions", "omlx/chat_completion_stream.sse"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_stream.sse"},
		{hint.VLLM, "/v1/chat/completions", "vllm/chat_completion_reasoning_stream.sse"},
		{hint.Gufo, "/v1/chat/completions", "gufo/chat_completion_draft_stream.sse"},
		{hint.Gufo, "/v1/chat/completions", "gufo/chat_completion_draft.json"},
		{hint.Crucible, "/v1/chat/completions", "crucible/chat_completion.json"},
		{hint.Crucible, "/v1/chat/completions", "crucible/chat_completion_stream.sse"},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			want := parseUsageFixture(t, tt.upstream, tt.path, tt.file)
			got := parseUsageFixture(t, hint.Unknown, tt.path, tt.file)
			assert.Equal(t, want.Found, got.Found)
			assert.Equal(t, want.Tokens, got.Tokens)
		})
	}
}

func TestUsage_Auto_Precedence(t *testing.T) {
	const flm = `,"prefill_speed_tps":20,"decoding_speed_tps":15`
	const omlx = `,"prompt_tokens_per_second":63.74,"generation_tokens_per_second":66.38`
	const tensorfold = `,"tensorfold":{"prefill_s":0.4,"decode_s":2,"cached":16}`
	const timings = `,"timings":{"prompt_n":40,"predicted_n":8,"cache_n":16,"prompt_per_second":100,"predicted_per_second":40}`
	const metrics = `,"metrics":{"time_to_first_token_ms":200,"mean_itl_ms":10}`
	tests := []struct {
		name       string
		rates      string
		extra      string
		wantPrompt float64
		wantGen    float64
	}{
		{"TabbyAPI over oMLX", `,"prompt_tokens_per_sec":35.17,"completion_tokens_per_sec":17.11` + omlx, "", 35.17, 17.11},
		{"TabbyAPI zero over oMLX", `,"prompt_tokens_per_sec":0,"completion_tokens_per_sec":0` + omlx, "", 0, 0},
		{"TabbyAPI null falls back to oMLX", `,"prompt_tokens_per_sec":null,"completion_tokens_per_sec":null` + omlx, "", 63.74, 66.38},
		{"per field: TabbyAPI prompt, oMLX generation", `,"prompt_tokens_per_sec":35.17` + omlx, "", 35.17, 66.38},
		{"per field: oMLX prompt, TabbyAPI generation", `,"completion_tokens_per_sec":17.11` + omlx, "", 63.74, 17.11},
		{"TensorFold over usage rates", `,"prompt_tokens_per_sec":35.17,"completion_tokens_per_sec":17.11` + omlx, tensorfold, 100, 4},
		{"timings over TensorFold", "", tensorfold + timings, 100, 40},
		{"vLLM metrics over TensorFold", "", tensorfold + metrics, 200, 100},
		{"invalid TensorFold keeps usage rates", `,"prompt_tokens_per_sec":35.17,"completion_tokens_per_sec":17.11`, `,"tensorfold":{"prefill_s":null,"decode_s":null}`, 35.17, 17.11},
		{"timings over usage rates", omlx, timings, 100, 40},
		{"Hipfire timings over usage rates", omlx, `,"timings":{"prefill_tok_s":200,"decode_tok_s":50}`, 200, 50},
		{"Hipfire null preserves usage rates", omlx, `,"timings":{"prefill_tok_s":null,"decode_tok_s":null}`, 63.74, 66.38},
		{"FastFlowLM zero is reported", `,"prefill_speed_tps":0,"decoding_speed_tps":0`, "", 0, 0},
		{"FastFlowLM null and negative rates are unknown", `,"prefill_speed_tps":null,"decoding_speed_tps":-10`, "", -1, -1},
		{"FastFlowLM missing and string rates are unknown", `,"decoding_speed_tps":"15"`, "", -1, -1},
		{"FastFlowLM keeps the reported rate", `,"decoding_speed_tps":15`, "", -1, 15},
		{"oMLX takes precedence over FastFlowLM", flm + omlx, "", 63.74, 66.38},
		{"timings take precedence over FastFlowLM", flm, timings, 100, 40},
		{"Hipfire timings take precedence over FastFlowLM", flm, `,"timings":{"prefill_tok_s":200,"decode_tok_s":50}`, 200, 50},
		{"FastFlowLM fills the rate missing from Hipfire", flm, `,"timings":{"prefill_tok_s":200}`, 200, 15},
		{"vLLM metrics over usage rates", omlx, metrics, 200, 100},
		{"vLLM metrics over timings", omlx, timings + metrics, 200, 100},
	}
	for _, tt := range tests {
		body := `{"usage":{"prompt_tokens":56,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":16}` + tt.rates + `}` + tt.extra + `}`
		t.Run(tt.name+"/JSON", func(t *testing.T) {
			u := parseUsageJSON(t, hint.Unknown, "/v1/chat/completions", body)
			assert.Equal(t, tt.wantPrompt, u.Tokens.PromptPerSecond)
			assert.Equal(t, tt.wantGen, u.Tokens.TokensPerSecond)
		})
		t.Run(tt.name+"/SSE", func(t *testing.T) {
			u := parseUsageStream(t, hint.Unknown, "/v1/chat/completions", contentChunk, body)
			assert.Equal(t, tt.wantPrompt, u.Tokens.PromptPerSecond)
			assert.Equal(t, tt.wantGen, u.Tokens.TokensPerSecond)
		})
	}
}

func TestUsage_Auto_TensorFoldSpeculative(t *testing.T) {
	// A peer proxying TensorFold passes the speculative object through; auto
	// must map its counters like the dedicated extractor does.
	u := parseUsageJSON(t, hint.Unknown, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":56,"completion_tokens":8},"tensorfold":{"prefill_s":0.5},"speculative":{"drafted":10,"accepted":4}}`)
	assert.Equal(t, 10, u.Tokens.DraftTokens)
	assert.Equal(t, 4, u.Tokens.DraftAccTokens)
}

func TestUsage_Auto_TimingsDraftTokensSurviveEmptyMetrics(t *testing.T) {
	// An empty speculative_decoding object must not clobber timings' counts.
	u := parseUsageJSON(t, hint.Unknown, "/v1/chat/completions",
		`{"timings":{"prompt_n":20,"predicted_n":50,"draft_n":30,"draft_n_accepted":12},"metrics":{"speculative_decoding":{}}}`)
	assert.Equal(t, 30, u.Tokens.DraftTokens)
	assert.Equal(t, 12, u.Tokens.DraftAccTokens)
	assert.Equal(t, -1, u.Tokens.DraftRounds, "llama-server timings report no round count")
}

func TestUsage_Auto_GufoTimingsDraftRounds(t *testing.T) {
	// A gufo stream behind an unknown hint still gets rounds: the auto
	// parser reads draft_rounds beside draft_n / draft_n_accepted in the
	// llama.cpp-style timings.
	u := parseUsageJSON(t, hint.Unknown, "/v1/chat/completions",
		`{"usage":{"prompt_tokens":65245,"completion_tokens":470,"prompt_tokens_details":{"cached_tokens":59193},`+
			`"gufo":{"queue_ms":21.145}},`+
			`"timings":{"prompt_n":6052,"predicted_n":470,"cache_n":59193,`+
			`"draft_rounds":209,"draft_n":374,"draft_n_accepted":261,`+
			`"prompt_ms":7169.801429,"predicted_ms":9806.722795,`+
			`"cache_restore_ms":100.5}}`)
	assert.Equal(t, 374, u.Tokens.DraftTokens)
	assert.Equal(t, 261, u.Tokens.DraftAccTokens)
	assert.Equal(t, 209, u.Tokens.DraftRounds)
	assert.Equal(t, 7169, u.Tokens.PromptMs)
	assert.Equal(t, 9806, u.Tokens.DecodeMs)
	assert.Equal(t, 100, u.Tokens.CacheRestoreMs)
	assert.Equal(t, 21, u.Tokens.QueueMs, "from the usage gufo object")
}

func TestUsage_Auto_OpenAICompatibleKeepsServerRates(t *testing.T) {
	// capcompat names any unrecognized local server OpenAICompatible; it may
	// be a TabbyAPI or oMLX build, so its rates must still be read.
	u := parseUsageFixture(t, hint.OpenAICompatible, "/v1/chat/completions", "tabbyapi/chat_completion.json")
	assert.Equal(t, 35.17, u.Tokens.PromptPerSecond)
	assert.Equal(t, 17.11, u.Tokens.TokensPerSecond)
}
