package usage

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newTestStream() *Stream {
	return NewStream("/v1/chat/completions", time.Now(), func() (hint.Upstream, bool) { return hint.Unknown, true })
}

func TestStream_AnyChunking(t *testing.T) {
	// The last line has no newline.
	const body = ": comment\r\nevent: message\r\ndata: {\"choices\":[]}\r\n\r\ndata: [DONE]\n" +
		"data:{\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}"
	for size := 1; size <= len(body); size++ {
		s := newTestStream()
		for chunk := range slices.Chunk([]byte(body), size) {
			s.Write(chunk)
			clear(chunk) // the caller may reuse it
		}
		u, err := s.Usage()
		require.NoError(t, err, "chunk size %d", size)
		assert.Equal(t, 3, u.Tokens.InputTokens, "chunk size %d", size)
		assert.Equal(t, 4, u.Tokens.OutputTokens, "chunk size %d", size)
	}
}

func TestStream_MultilineUsage(t *testing.T) {
	const body = "event: message_start\r\n" +
		"data: {\"message\":{\"usage\":{\r\n" +
		": keep-alive\r\n" +
		"data:\"input_tokens\":7,\"cache_read_input_tokens\":2}}}\r\n\r\n" +
		"event: message_delta\r\n" +
		"data: {\"usage\":\r\n" +
		"data: {\"output_tokens\":4}}"
	for size := 1; size <= len(body); size++ {
		s := NewStream("/v1/messages", time.Now(), func() (hint.Upstream, bool) { return hint.Anthropic, true })
		for chunk := range slices.Chunk([]byte(body), size) {
			s.Write(chunk)
			clear(chunk)
		}
		u, err := s.Usage()
		require.NoError(t, err, "chunk size %d", size)
		assert.Equal(t, 9, u.Tokens.InputTokens, "input_tokens + cache_read_input_tokens")
		assert.Equal(t, 2, u.Tokens.CachedTokens)
		assert.Equal(t, 4, u.Tokens.OutputTokens)
	}
}

func TestStream_DoesNotJoinSeparateEvents(t *testing.T) {
	s := newTestStream()
	s.Write([]byte("data: {\"usage\":\n\ndata: {\"prompt_tokens\":3}}\n\n"))
	_, err := s.Usage()
	assert.ErrorContains(t, err, "no valid JSON data found in stream")
}

func TestStream_HoldsOnlyTheUnfinishedLine(t *testing.T) {
	s := newTestStream()
	for range 3 {
		s.Write([]byte("data: {\"choices\":[]}\n\ndata: "))
		assert.Equal(t, "data: ", string(s.buf))
		s.Write([]byte("{}\n"))
		assert.Empty(t, s.buf)
	}
}

func TestStream_WaitsForUpstream(t *testing.T) {
	const event = `data: {"usage":{"prompt_tokens":10,"completion_tokens":20},` +
		`"metrics":{"time_to_first_token_ms":100,"mean_itl_ms":20}}` + "\n"
	for _, learned := range []bool{true, false} {
		var known bool
		s := NewStream("/v1/chat/completions", time.Now(), func() (hint.Upstream, bool) { return hint.VLLM, known })
		s.Write([]byte(event))
		assert.Nil(t, s.parser)
		known = learned
		s.Write([]byte("\n"))
		assert.Equal(t, learned, s.parser != nil)

		u, err := s.Usage()
		require.NoError(t, err)
		assert.Equal(t, 20, u.Tokens.OutputTokens, "events before the upstream was known are read")
		assert.InDelta(t, 50.0, u.Tokens.TokensPerSecond, 1e-9)
	}
}

type panickyParser struct{}

func (panickyParser) event(gjson.Result) { panic("bad event") }
func (panickyParser) usage() Usage       { return Usage{Found: true} }

func TestStream_ParserPanicBecomesAnError(t *testing.T) {
	for name, body := range map[string]string{"while streaming": "data: {}\n", "on the last line": "data: {}"} {
		t.Run(name, func(t *testing.T) {
			s := newTestStream()
			s.parser = panickyParser{}
			s.Write([]byte(body))
			u, err := s.Usage()
			assert.ErrorContains(t, err, "bad event")
			assert.False(t, u.Found)
		})
	}
}

// Recopying the unfinished line on every Write takes over 100 GB of copying
// here, so the limit has a wide margin on slow machines.
func TestStream_LongLineIsNotRecopied(t *testing.T) {
	s := newTestStream()
	chunk := bytes.Repeat([]byte("x"), 1<<10)
	start := time.Now()
	for range 16 << 10 {
		s.Write(chunk)
	}
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Len(t, s.buf, 16<<20)
}

func TestStream_MalformedLineDoesNotHoldTheRestOfTheStream(t *testing.T) {
	s := newTestStream()
	s.Write([]byte("data: {bad json}\ndata: {\"usage\":{\"prompt_tokens\":7}}\n"))
	line := []byte("data: {\"text\":\"" + strings.Repeat("x", 4096) + "\"}\n")
	for range 256 {
		s.Write(line)
	}
	// No blank line or end of stream has arrived yet.
	assert.Equal(t, 7, s.parser.usage().Tokens.InputTokens)
	assert.Zero(t, len(s.pending))
	s.Write([]byte("data: {\"usage\":{\"completion_tokens\":4}}\n\n"))
	u, err := s.Usage()
	require.NoError(t, err)
	assert.Equal(t, 7, u.Tokens.InputTokens)
	assert.Equal(t, 4, u.Tokens.OutputTokens)
}
