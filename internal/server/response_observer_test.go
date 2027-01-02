package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newObservedWriter wraps w the way the metrics middleware does for r, with a
// capture that stores the response body.
func newObservedWriter(w http.ResponseWriter, r *http.Request) (*exchange.Writer, *responseObserver) {
	h := hint.From(r.Context())
	if h == nil {
		h = &hint.Request{}
	}
	ex := exchange.Wrap(w)
	obs := newResponseObserver(ex, r.URL.Path, h, true)
	ex.Attach(obs)
	return ex, obs
}

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := io.WriteString(zw, s)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestResponseObserver_KeepsOnlyWhatIsRead(t *testing.T) {
	const body = "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n"
	tests := []struct {
		name        string
		status      int
		contentType string
		encoding    string
		capture     bool
		wantStream  bool
		wantKept    bool
	}{
		{"stream", 200, "text/event-stream", "", false, true, false},
		{"captured stream", 200, "text/event-stream", "", true, true, true},
		{"compressed stream", 200, "text/event-stream", "gzip", false, false, true},
		{"json", 200, "application/json", "", false, false, true},
		{"no content type", 200, "", "", false, false, true},
		{"audio", 200, "audio/mpeg", "", false, false, false},
		{"captured audio", 200, "audio/mpeg", "", true, false, true},
		{"error", 500, "text/event-stream", "", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ex := exchange.Wrap(httptest.NewRecorder())
			obs := newResponseObserver(ex, "/v1/chat/completions", &hint.Request{}, tt.capture)
			ex.Attach(obs)
			ex.Header().Set("Content-Type", tt.contentType)
			ex.Header().Set("Content-Encoding", tt.encoding)
			ex.WriteHeader(tt.status)
			_, err := ex.Write([]byte(body))
			require.NoError(t, err)

			assert.Equal(t, tt.wantStream, obs.stream != nil, "reads the stream")
			assert.Equal(t, tt.wantKept, obs.body.Len() > 0, "keeps the body")
			assert.EqualValues(t, len(body), obs.size)
		})
	}
}

func TestResponseObserver_DecodedBody(t *testing.T) {
	decoded := func(encoding string, body []byte) ([]byte, error) {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		ex, obs := newObservedWriter(httptest.NewRecorder(), r)
		ex.Header().Set("Content-Encoding", encoding)
		_, err := ex.Write(body)
		require.NoError(t, err)
		return obs.decodedBody()
	}

	got, err := decoded("", []byte("plain"))
	require.NoError(t, err)
	assert.Equal(t, "plain", string(got))

	got, err = decoded("gzip", gzipped(t, "squeezed"))
	require.NoError(t, err)
	assert.Equal(t, "squeezed", string(got))

	// No raw bytes may be returned when they cannot be decoded.
	got, err = decoded("gzip", []byte("not-really-gzip"))
	assert.Error(t, err)
	assert.Nil(t, got)
}

// The router starts a chat stream with loading messages before it knows which
// server will answer, so the extractor must be picked after them.
func TestServer_MetricsMiddleware_StreamAfterLoadingMessages(t *testing.T) {
	const loading = "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"loading\"}}]}\n\n"
	// Only the vLLM extractor ignores timings in favor of metrics.
	const answer = "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20}," +
		"\"timings\":{\"draft_n\":7,\"draft_n_accepted\":5}," +
		"\"metrics\":{\"time_to_first_token_ms\":100,\"mean_itl_ms\":20}}\n\ndata: [DONE]\n\n"

	run := func(t *testing.T, encoding string, body []byte) (ActivityLogEntry, string) {
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
		cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
		handler := chain.New(
			CreateInflightMiddleware(newInflightTracker(), cfg),
			CreateMetricsMiddleware(mm, cfg),
		).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, loading)
			h := hint.From(r.Context())
			h.Route, h.Upstream = hint.RouteLocal, hint.VLLM
			if encoding != "" {
				w.Header().Set("Content-Encoding", encoding)
			}
			for chunk := range slices.Chunk(body, 7) {
				_, _ = w.Write(chunk)
			}
		})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, chatRequest("m"))
		entries := metricsEntries(t, mm)
		require.Len(t, entries, 1)
		return entries[0], w.Body.String()
	}

	t.Run("plain", func(t *testing.T) {
		entry, body := run(t, "", []byte(answer))
		assert.Equal(t, loading+answer, body)
		assert.Equal(t, 10, entry.Tokens.InputTokens)
		assert.Equal(t, 20, entry.Tokens.OutputTokens)
		assert.InDelta(t, 50.0, entry.Tokens.TokensPerSecond, 1e-9)
		assert.Equal(t, -1, entry.Tokens.DraftTokens)
		assert.Empty(t, entry.ErrorMsg)
	})

	t.Run("compressed answer", func(t *testing.T) {
		entry, _ := run(t, "gzip", gzipped(t, answer))
		assert.True(t, strings.HasPrefix(entry.ErrorMsg, "response decompression failed"), entry.ErrorMsg)
	})
}

func TestServer_MetricsMiddleware_CompressedStream(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
	const body = "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n"
	handler := CreateMetricsMiddleware(mm, cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gzipped(t, body))
	}))
	handler.ServeHTTP(httptest.NewRecorder(), chatRequest("m"))

	entries := metricsEntries(t, mm)
	require.Len(t, entries, 1)
	assert.Equal(t, 3, entries[0].Tokens.InputTokens)
	assert.Equal(t, 4, entries[0].Tokens.OutputTokens)
	capture := mm.getCaptureByID(entries[0].CaptureID)
	require.NotNil(t, capture)
	assert.Equal(t, body, string(capture.RespBody))
}

func TestResponseObserver_UsesResponseLength(t *testing.T) {
	const size = 768 << 10
	rec := httptest.NewRecorder()
	bc, obs := newObservedWriter(rec, chatRequest("m"))
	bc.Header().Set("Content-Length", strconv.Itoa(size))
	chunk := bytes.Repeat([]byte("a"), 32<<10)
	for sent := 0; sent < size; sent += len(chunk) {
		if n, err := bc.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("write = %d, %v", n, err)
		}
		if sent == 0 && obs.body.Cap() >= size {
			t.Fatal("reserved the entire response on the first write")
		}
		if sent == 256<<10 && obs.body.Cap() < size {
			t.Fatalf("capacity %d still needs another allocation for %d bytes", obs.body.Cap(), size)
		}
	}
	if rec.Body.Len() != size || !bytes.Equal(rec.Body.Bytes(), obs.body.Bytes()) {
		t.Fatal("recorded body differs from response")
	}
}

func TestResponseObserver_ResponseLengthIsOnlyAHint(t *testing.T) {
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	for _, length := range []string{"", "invalid", "-1", "16", "99999999999999999999", "4194304"} {
		rec := httptest.NewRecorder()
		bc, obs := newObservedWriter(rec, chatRequest("m"))
		if length != "" {
			bc.Header().Set("Content-Length", length)
		}
		for range 3 {
			if _, err := bc.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		if obs.body.Cap() > 256<<10 {
			t.Errorf("Content-Length %q grew a short response to %d bytes", length, obs.body.Cap())
		}
		if rec.Body.Len() != 3*len(chunk) || !bytes.Equal(rec.Body.Bytes(), obs.body.Bytes()) {
			t.Errorf("Content-Length %q changed the response", length)
		}
	}
}

func TestMetricsMonitor_GzipStreamUsage(t *testing.T) {
	// The usage event straddles a decompression buffer boundary and
	// ends without a newline. Ignore it if the gzip trailer is missing.
	body := strings.Repeat(": padding\n", 3275) + "data: {\"usage\":{\"prompt_tokens\":13,\"completion_tokens\":29}}"
	compressed := gzipped(t, body)
	for _, tc := range []struct {
		name      string
		capture   int
		truncated bool
	}{
		{"usage only", 0, false}, {"capture", 1, false}, {"incomplete", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := logmon.NewWriter(io.Discard)
			defer log.Close()
			mm := newTestMetricsMonitor(t, log, 10, tc.capture)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			w := exchange.Wrap(httptest.NewRecorder())
			obs := newResponseObserver(w, req.URL.Path, &hint.Request{}, tc.capture > 0)
			w.Attach(obs)
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			data := compressed
			if tc.truncated {
				data = data[:len(data)-4]
			}
			_, err := w.Write(data)
			require.NoError(t, err)
			mm.record("m", hint.TaskChat, req, obs, captureAll, nil, nil)
			rows := metricsEntries(t, mm)
			require.Len(t, rows, 1)
			row := rows[0]
			require.Equal(t, tc.capture == 0 && !tc.truncated, obs.stream != nil)
			if tc.truncated {
				require.Contains(t, row.ErrorMsg, "decompression failed")
				require.Zero(t, row.Tokens.OutputTokens)
				return
			}
			require.Empty(t, row.ErrorMsg)
			require.Equal(t, 13, row.Tokens.InputTokens)
			require.Equal(t, 29, row.Tokens.OutputTokens)
			require.Equal(t, tc.capture > 0, row.HasCapture)
			if row.HasCapture {
				require.Equal(t, body, string(mm.getCaptureByID(row.CaptureID).RespBody))
			}
		})
	}
}
