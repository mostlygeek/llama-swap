package usage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helpers shared by the <upstream>_test.go files.

// parseUsageFixture runs a recorded response from testdata through the
// extractor for u. A .sse file is sent as an event stream, anything else as
// a JSON body. Fixtures live in one directory per upstream, e.g.
// testdata/vllm/chat_completion_stream.sse.
func parseUsageFixture(t *testing.T, u hint.Upstream, path, file string) Usage {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", file))
	require.NoError(t, err)
	contentType := "application/json"
	if strings.HasSuffix(file, ".sse") {
		contentType = "text/event-stream"
	}
	usage, err := Extract(u, path, contentType, body, time.Now())
	require.NoError(t, err)
	return usage
}

// parseUsageJSON runs a non-streaming body through the extractor for u.
func parseUsageJSON(t *testing.T, u hint.Upstream, path, body string) Usage {
	t.Helper()
	usage, err := Extract(u, path, "application/json", []byte(body), time.Now())
	require.NoError(t, err)
	return usage
}

// parseUsageStream sends each event as an SSE data: line, followed by
// [DONE], through the extractor for u.
func parseUsageStream(t *testing.T, u hint.Upstream, path string, events ...string) Usage {
	t.Helper()
	usage, err := Extract(u, path, "text/event-stream", []byte(sseBody(events...)), time.Now())
	require.NoError(t, err)
	return usage
}

func sseBody(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	return b.String()
}

// contentChunk is a streamed chat chunk with no usage, the shape of every
// chunk before the last.
const contentChunk = `{"choices":[{"delta":{"content":"hi"}}]}`

// Tests of the dispatch in usage.go. Each extractor's own parsing is tested
// in its <upstream>_test.go file.

func TestUsage_ExtractorFor(t *testing.T) {
	tests := []struct {
		upstream hint.Upstream
		want     usageExtractor
	}{
		{hint.LlamaServer, llamaServerExtractor{}},
		{hint.Gufo, gufoExtractor{}},
		{hint.Crucible, crucibleExtractor{}},
		{hint.VLLM, vllmExtractor{}},
		{hint.TabbyAPI, tabbyAPIExtractor{}},
		{hint.OMLX, omlxExtractor{}},
		{hint.TensorFold, tensorFoldExtractor{}},
		{hint.Kyojin, kyojinExtractor{}},
		{hint.Radiance, radianceExtractor{}},
		{hint.OpenAI, apiExtractor{}},
		{hint.Anthropic, apiExtractor{}},
		{hint.OpenRouter, apiExtractor{}},
		{hint.OpenAICompatible, autoExtractor{}},
		{hint.Halogen, halogenExtractor{}},
		{hint.Hipfire, hipfireExtractor{}},
		{hint.FastFlowLM, fastFlowLMExtractor{}},
		{hint.LlamaSwap, autoExtractor{}},
		{hint.Unknown, autoExtractor{}},
	}
	for _, tt := range tests {
		assert.IsType(t, tt.want, extractorFor(tt.upstream), "upstream %q", tt.upstream)
	}
}

func TestUsage_APIReaderForPath(t *testing.T) {
	anthropic := `{"usage":{"input_tokens":5,"output_tokens":2}}`
	chat := `{"usage":{"prompt_tokens":5,"completion_tokens":2}}`
	tests := []struct {
		path string
		body string
	}{
		{"/v1/messages", anthropic},
		{"/v/messages", anthropic},
		{"/v1/chat/completions", chat},
		{"/v1/embeddings", chat},
	}
	for _, tt := range tests {
		u := parseUsageJSON(t, hint.OpenAICompatible, tt.path, tt.body)
		assert.Equal(t, 5, u.Tokens.InputTokens, tt.path)
		assert.Equal(t, 2, u.Tokens.OutputTokens, tt.path)
	}
}

func TestUsage_StreamWithoutUsageIsAnError(t *testing.T) {
	_, err := Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", []byte(sseBody(contentChunk)), time.Now())
	assert.ErrorContains(t, err, "no valid JSON data found in stream")
}

func TestUsage_InvalidJSONIsAnError(t *testing.T) {
	_, err := Extract(hint.Unknown, "/v1/chat/completions", "application/json", []byte("not json"), time.Now())
	assert.ErrorContains(t, err, "invalid JSON in response body")
}

func TestUsage_JSONWithoutUsageIsNotFound(t *testing.T) {
	u := parseUsageJSON(t, hint.Unknown, "/v1/chat/completions", `{"error":"boom"}`)
	assert.False(t, u.Found)
}

func TestUsage_UnrecognizedUsageObjectIsFound(t *testing.T) {
	u := parseUsageJSON(t, hint.Unknown, "/v1/images/generations", `{"usage":{"images":1}}`)
	assert.True(t, u.Found, "a usage object counts as reported even with unknown fields")
}

func TestUsage_SSESkipsNonDataLines(t *testing.T) {
	body := "event: message\n: comment\ndata:\ndata: {bad json}\n" +
		"data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\ndata: [DONE]\n"
	u, err := Extract(hint.Unknown, "/v1/chat/completions", "text/event-stream", []byte(body), time.Now())
	require.NoError(t, err)
	assert.Equal(t, 3, u.Tokens.InputTokens)
	assert.Equal(t, 4, u.Tokens.OutputTokens)
}

func TestUsage_EmbeddingMetadata(t *testing.T) {
	const raw = `{"usage":{"prompt_tokens":37},"data":[{"embedding":[0.1,0.2]}],"timings":{"prompt_ms":12}}`
	for _, path := range []string{"/v1/embeddings", "/v/embeddings", "/embeddings"} {
		body := []byte(raw)
		u, err := Extract(hint.Unknown, path, "application/json", body, time.Now())
		require.NoError(t, err)
		assert.True(t, u.Found)
		assert.Equal(t, 37, u.Tokens.InputTokens)
		assert.Equal(t, 12, u.Tokens.PromptMs)
		assert.Equal(t, raw, string(body), "captures still need the complete response")
	}

	// The vector itself must still be valid JSON.
	_, err := Extract(hint.OpenAI, "/v1/embeddings", "application/json",
		[]byte(`{"data":[{"embedding":[1,]}],"usage":{"prompt_tokens":37}}`), time.Now())
	require.Error(t, err)
}

func BenchmarkUsage_EmbeddingBatch(b *testing.B) {
	vector := `{"embedding":[` + strings.Repeat("0.12345,", 4095) + "0.12345]}"
	body := []byte(`{"data":[` + strings.Repeat(vector+",", 127) + vector + `],"usage":{"prompt_tokens":37}}`)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Extract(hint.Unknown, "/v1/embeddings", "application/json", body, time.Now()); err != nil {
			b.Fatal(err)
		}
	}
}

func TestUsage_ContentTypes(t *testing.T) {
	for _, contentType := range []string{"audio/mpeg", "audio/wav", "application/octet-stream", "text/plain", "text/html", "audio/pcm; rate=24000"} {
		t.Run(contentType, func(t *testing.T) {
			u, err := Extract(hint.Unknown, "/v1/audio/speech", contentType, []byte{0xff, 0x00, 0x12}, time.Now())
			require.NoError(t, err)
			assert.False(t, u.Found)
		})
	}
	for _, contentType := range []string{"", "application/json", "application/json; charset=utf-8", "application/vnd.api+json"} {
		t.Run(contentType, func(t *testing.T) {
			u, err := Extract(hint.Unknown, "/v1/audio/speech", contentType, []byte(`{"usage":{"input_tokens":5,"output_tokens":2}}`), time.Now())
			require.NoError(t, err)
			assert.True(t, u.Found)
			assert.Equal(t, 5, u.Tokens.InputTokens)
			assert.Equal(t, 2, u.Tokens.OutputTokens)
			_, err = Extract(hint.Unknown, "/v1/audio/speech", contentType, []byte("invalid"), time.Now())
			assert.ErrorContains(t, err, "invalid JSON")
		})
	}
}

func TestUsage_RealtimeJSON(t *testing.T) {
	u := parseUsageJSON(t, hint.Unknown, "/v1/realtime", `{"type":"response.done","response":{"usage":{"input_tokens":20,"output_tokens":8,"input_token_details":{"cached_tokens":10}}}}`)
	assert.True(t, u.Found)
	assert.Equal(t, 20, u.Tokens.InputTokens)
	assert.Equal(t, 8, u.Tokens.OutputTokens)
	assert.Equal(t, 10, u.Tokens.CachedTokens)
}

// TestUsage_UnknownTimingDefaults pins the shared initialization invariant:
// a response without mapped timing fields must leave every timing metric
// unknown (-1) for every extractor, never a zero that looks measured. The
// auto-parity test cannot catch a shared-init regression because both sides
// would go wrong together.
func TestUsage_UnknownTimingDefaults(t *testing.T) {
	for _, upstream := range []hint.Upstream{
		hint.LlamaServer,
		hint.Gufo,
		hint.Crucible,
		hint.Halogen,
		hint.Kyojin,
		hint.Radiance,
		hint.VLLM,
		hint.TensorFold,
		hint.TabbyAPI,
		hint.OMLX,
		hint.Hipfire,
		hint.FastFlowLM,
		hint.OpenAI,
		hint.Anthropic,
		hint.OpenRouter,
		hint.OpenAICompatible,
		hint.LlamaSwap,
		hint.Unknown,
	} {
		t.Run(string(upstream), func(t *testing.T) {
			u := parseUsageJSON(t, upstream, "/v1/chat/completions",
				`{"usage":{"prompt_tokens":12,"completion_tokens":8}}`)

			assert.True(t, u.Found)
			assert.Equal(t, 12, u.Tokens.InputTokens)
			assert.Equal(t, 8, u.Tokens.OutputTokens)

			assert.Equal(t, -1, u.Tokens.PromptMs)
			assert.Equal(t, -1, u.Tokens.DecodeMs)
			assert.Equal(t, -1, u.Tokens.QueueMs)
			assert.Equal(t, -1, u.Tokens.CacheRestoreMs)
		})
	}
}
