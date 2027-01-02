package server

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServer_ActivitySourceStripsClientPort(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		want       string
	}{
		{name: "IPv4", remoteAddr: "192.168.1.10:54321", want: "ip:192.168.1.10"},
		{name: "IPv6", remoteAddr: "[2001:db8::10]:54321", want: "ip:2001:db8::10"},
		{name: "missing port", remoteAddr: "localhost", want: "ip:localhost"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = test.remoteAddr
			if got := activitySource(r); got != test.want {
				t.Fatalf("activitySource() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServer_ActivitySourceForwardedHeaders(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*http.Request)
		want  string
	}{
		{"x-forwarded-for", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.10, 10.0.0.1")
		}, "xff:203.0.113.10"},
		{"x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.20"},
		{"x-forwarded-for takes priority over x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "203.0.113.10")
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.10"},
		{"x-forwarded-for whitespace-only first entry falls back to x-real-ip", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", "   , 10.0.0.1")
			r.Header.Set("X-Real-IP", "203.0.113.20")
		}, "xff:203.0.113.20"},
		{"x-forwarded-for empty first entry falls back to remote addr", func(r *http.Request) {
			r.Header.Set("X-Forwarded-For", ",10.0.0.1")
		}, "ip:192.168.1.10"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = "192.168.1.10:54321"
			test.setup(r)
			if got := activitySource(r); got != test.want {
				t.Fatalf("activitySource() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServer_MetricsMiddleware_OMLX(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "JSON"
		if streaming {
			name = "SSE"
		}
		t.Run(name, func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			body := `{"usage":{"prompt_tokens":56,"completion_tokens":8,"prompt_tokens_per_second":63.74,"generation_tokens_per_second":66.38}}`
			contentType := "application/json"
			if streaming {
				contentType = "text/event-stream"
				body = "data: " + body + "\n\ndata: [DONE]\n\n"
			}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				io.WriteString(w, body)
			})
			r := chatRequest("m")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK || w.Body.String() != body {
				t.Fatalf("response = %d %q, want 200 %q", w.Code, w.Body.String(), body)
			}
			entries := metricsEntries(t, mm)
			if len(entries) != 1 {
				t.Fatalf("want 1 entry, got %d", len(entries))
			}
			entry := entries[0]
			if entry.Model != "m" || entry.Tokens.InputTokens != 56 || entry.Tokens.OutputTokens != 8 || entry.Tokens.PromptPerSecond != 63.74 || entry.Tokens.TokensPerSecond != 66.38 {
				t.Fatalf("recorded activity = %+v", entry)
			}
		})
	}
}

// TestServer_MetricsMiddleware_AcceptEncoding checks the middleware deletes
// Accept-Encoding when filtering leaves nothing supported, instead of
// forwarding an empty value that the transport duplicates with its own gzip.
// See #1546.
func TestServer_MetricsMiddleware_AcceptEncoding(t *testing.T) {
	tests := []struct {
		name string
		in   string // empty means the client sent no header
		want []string
	}{
		{"identity only is deleted", "identity", nil},
		{"br only is deleted", "br", nil},
		{"identity and br are deleted", "identity, br", nil},
		{"gzip survives filtering", "gzip, br", []string{"gzip"}},
		{"gzip alone is kept", "gzip", []string{"gzip"}},
		{"no header stays absent", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			var got []string
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Values("Accept-Encoding")
				if _, ok := r.Header["Accept-Encoding"]; !ok {
					got = nil
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"usage":{}}`)
			})
			r := chatRequest("m")
			if tt.in != "" {
				r.Header.Set("Accept-Encoding", tt.in)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("response = %d, want 200", w.Code)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("downstream Accept-Encoding = %q, want %q", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("downstream Accept-Encoding = %q, want %q", got, tt.want)
				}
			}
		})
	}
}

// TestServer_MetricsMiddleware_TensorFold runs the captured TensorFold
// responses from #1226 through the middleware and checks the client still
// receives them unchanged.
func TestServer_MetricsMiddleware_TensorFold(t *testing.T) {
	tests := []struct {
		name, file, contentType string
		input, output           int
		wantPrompt, wantGen     float64
		wantDraft, wantAcc      int
	}{
		{"JSON", "chat_completion.json", "application/json", 63, 64, 63 / 0.1146, 64 / 2.0696, 63, 36},
		{"SSE", "chat_completion_stream.sse", "text/event-stream", 59, 32, 59 / 0.2393, 32 / 0.7758, 34, 22},
		{"SSE renamed fields", "chat_completion_stream_v2.sse", "text/event-stream", 160029, 11811, 160029 / 57.476540016, 46.31119504068745, 9952, 5713},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join("usage", "testdata", "tensorfold", tt.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			handler := chain.New(CreateMetricsMiddleware(mm, cfg)).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.Write(body)
			})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, chatRequest("m"))
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), body) {
				t.Fatalf("response = %d, want 200 with the fixture body", w.Code)
			}
			entries := metricsEntries(t, mm)
			if len(entries) != 1 {
				t.Fatalf("want 1 entry, got %d", len(entries))
			}
			got := entries[0].Tokens
			if entries[0].Model != "m" || got.InputTokens != tt.input || got.OutputTokens != tt.output || got.CachedTokens != 0 {
				t.Fatalf("recorded activity = %+v", entries[0])
			}
			if want := tt.wantPrompt; math.Abs(got.PromptPerSecond-want) > 1e-9 {
				t.Errorf("PromptPerSecond = %v, want %v", got.PromptPerSecond, want)
			}
			if want := tt.wantGen; math.Abs(got.TokensPerSecond-want) > 1e-9 {
				t.Errorf("TokensPerSecond = %v, want %v", got.TokensPerSecond, want)
			}
			if got.DraftTokens != tt.wantDraft || got.DraftAccTokens != tt.wantAcc {
				t.Errorf("drafts = %d/%d, want %d/%d", got.DraftAccTokens, got.DraftTokens, tt.wantAcc, tt.wantDraft)
			}
		})
	}
}

func TestMetricsMonitor_RecordMetadata(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"usage":{}}`))
	r = r.WithContext(swaputil.SetContext(r.Context(), swaputil.ReqContextData{
		ModelID:  "m",
		Metadata: map[string]string{"client": "web", "trace": "abc"},
	}))

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":2}}`))

	mm.record("m", hint.TaskChat, r, obs, 0, nil, nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].Metadata["client"] != "web" {
		t.Errorf("client = %q, want web", entries[0].Metadata["client"])
	}
	if entries[0].Metadata["trace"] != "abc" {
		t.Errorf("trace = %q, want abc", entries[0].Metadata["trace"])
	}
}

// TestMetricsMonitor_RecordClientClosed covers #1029: a client that hangs up
// before a response is written must not be filed as a successful (empty-body)
// metric. It is recorded with the 499 sentinel and a client-cancelled
// ErrorMsg, and skips the capture the upstream-failure path would store.
func TestMetricsMonitor_RecordClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	// Nothing is ever written: this is the cold-load cancellation shape.
	copier.MarkStatus(swaputil.StatusClientClosedRequest)

	mm.record("m", hint.TaskChat, r, obs, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.RespStatusCode != swaputil.StatusClientClosedRequest {
		t.Errorf("status = %d, want %d", entry.RespStatusCode, swaputil.StatusClientClosedRequest)
	}
	if entry.ErrorMsg != "client disconnected before response" {
		t.Errorf("error_msg = %q, want client-cancelled message", entry.ErrorMsg)
	}
	if entry.HasCapture {
		t.Error("a cancelled request has no response to capture")
	}
}

// TestServer_MetricsMiddleware_ClientClosed checks the middleware derives the
// sentinel for a handler that returns without writing, and that the marker
// propagates outward to the access-log recorder so both agree.
func TestServer_MetricsMiddleware_ClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}

	proxylog := logmon.NewWriter(io.Discard)
	handler := chain.New(
		CreateRequestLogMiddleware(proxylog),
		CreateMetricsMiddleware(mm, cfg),
	).ThenFunc(func(w http.ResponseWriter, r *http.Request) {})

	ctx, cancel := context.WithCancel(context.Background())
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.168.1.1:5000"
	cancel()

	handler.ServeHTTP(httptest.NewRecorder(), r)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].RespStatusCode != swaputil.StatusClientClosedRequest {
		t.Errorf("activity status = %d, want %d", entries[0].RespStatusCode, swaputil.StatusClientClosedRequest)
	}
	if line := string(proxylog.GetHistory()); !strings.Contains(line, "499 0") {
		t.Errorf("access log %q should report 499", line)
	}
}

// TestServer_MetricsMiddleware_ServerSideCancelIsNotClientClosed guards the
// distinction #1029's fix depends on. The inflight middleware derives a
// cancellable context that POST /api/inflight/{id}/cancel fires, so testing
// "is this request's context done?" would report an operator cancelling a
// request from the UI as a client that hung up.
func TestServer_MetricsMiddleware_ServerSideCancelIsNotClientClosed(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}

	proxylog := logmon.NewWriter(io.Discard)
	// The handler stands in for a dispatch that is cancelled mid-flight and
	// answers the still-connected client, as the proxy ErrorHandler does.
	handler := chain.New(
		CreateRequestLogMiddleware(proxylog),
		CreateMetricsMiddleware(mm, cfg),
	).ThenFunc(func(w http.ResponseWriter, r *http.Request) {
		derived, cancel := context.WithCancel(r.Context())
		defer cancel()
		cancel() // the operator cancels it
		r = r.WithContext(derived)
		if swaputil.MarkClientClosed(w, r) {
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	})

	body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "192.168.1.1:5000"

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusBadGateway {
		t.Errorf("client got %d, want %d: a connected client must be answered", w.Code, http.StatusBadGateway)
	}
	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].RespStatusCode == swaputil.StatusClientClosedRequest {
		t.Error("a server-side cancel must not be recorded as a client disconnect")
	}
	if line := string(proxylog.GetHistory()); strings.Contains(line, "499") {
		t.Errorf("access log %q should not report 499 for a connected client", line)
	}
}

// A response that is cut off already has its 200.
func TestServer_MetricsMiddleware_Aborted(t *testing.T) {
	for want, clientLeaves := range map[hint.TaskStatus]bool{hint.StatusCancelled: true, hint.StatusFailed: false} {
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		handler := CreateMetricsMiddleware(mm, config.Config{Models: map[string]config.ModelConfig{"m": {}}})(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {}\n\n")
				if clientLeaves {
					cancel()
				}
				swaputil.MarkAborted(w)
			}))
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), r)

		entries := metricsEntries(t, mm)
		if len(entries) != 1 {
			t.Fatalf("want 1 entry, got %d", len(entries))
		}
		if got := entries[0]; got.TaskStatus != string(want) || got.RespStatusCode != http.StatusOK || (got.ErrorMsg == "") != clientLeaves {
			t.Errorf("task status = %q, status = %d, error = %q, want %q", got.TaskStatus, got.RespStatusCode, got.ErrorMsg, want)
		}
	}
}

func TestServer_PeerStreamAbortRecordsActivity(t *testing.T) {
	for _, upstreamAborts := range []bool{false, true} {
		name, wantStatus := "client disconnect", hint.StatusCancelled
		if upstreamAborts {
			name, wantStatus = "upstream truncation", hint.StatusFailed
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			truncate := make(chan struct{})
			events := "data: " + `{"usage":{"prompt_tokens":4,"completion_tokens":1}}` + "\n\n"
			if !upstreamAborts {
				events += "data: [DONE]\n\n"
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, events)
				w.(http.Flusher).Flush()
				select {
				case <-truncate:
					panic(http.ErrAbortHandler)
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			defer upstream.Close()

			proxyURL, err := url.Parse(upstream.URL)
			require.NoError(t, err)
			cfg := config.Config{Peers: config.PeerDictionaryConfig{
				"peer": {Proxy: upstream.URL, ProxyURL: proxyURL, Models: []string{"m"}},
			}}
			peerRouter, err := router.NewPeer(cfg, logmon.NewWriter(io.Discard))
			require.NoError(t, err)
			s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), peerRouter)
			t.Cleanup(func() { require.NoError(t, s.Shutdown(time.Second)) })

			finished := make(chan struct{})
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				s.ServeHTTP(w, r)
			}))
			defer front.Close()

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/chat/completions",
				strings.NewReader(`{"model":"peer/m","stream":true}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			resp, err := front.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			received := make([]byte, len(events))
			_, err = io.ReadFull(resp.Body, received)
			require.NoError(t, err)
			require.Equal(t, events, string(received))
			if upstreamAborts {
				close(truncate)
				_, err = io.ReadAll(resp.Body)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			} else {
				require.NoError(t, resp.Body.Close())
			}

			select {
			case <-finished:
			case <-ctx.Done():
				t.Fatal("peer request did not finish")
			}
			entries := metricsEntries(t, s.metrics)
			require.Len(t, entries, 1)
			assert.Equal(t, "peer/m", entries[0].Model)
			assert.Equal(t, "peer", entries[0].Route)
			assert.Equal(t, "peer", entries[0].PeerID)
			assert.Equal(t, http.StatusOK, entries[0].RespStatusCode)
			assert.Equal(t, string(wantStatus), entries[0].TaskStatus)
			assert.EqualValues(t, 4, entries[0].Tokens.InputTokens)
			assert.EqualValues(t, 1, entries[0].Tokens.OutputTokens)
			assert.Contains(t, string(s.logs.HttpLogs.GetHistory()), "\"POST /v1/chat/completions HTTP/1.1\" 200 ")
		})
	}
}

func TestMetricsMonitor_RecordFailedRequestCapture(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqHeaders := map[string]string{"content-type": "application/json"}

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	copier.Header().Set("Content-Type", "application/json")
	copier.WriteHeader(http.StatusBadGateway)
	copier.Write([]byte(`{"error":{"message":"model unavailable"}}`))

	reqBody := []byte(`{"model":"m","messages":[]}`)
	mm.record("m", hint.TaskChat, r, obs, captureAll, reqBody, reqHeaders)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.RespStatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", entry.RespStatusCode, http.StatusBadGateway)
	}
	if entry.ErrorMsg != "model unavailable" {
		t.Errorf("error_msg = %q, want extracted message", entry.ErrorMsg)
	}
	if !entry.HasCapture {
		t.Fatal("failed request should capture the request so it can be inspected")
	}

	got := mm.getCaptureByID(entry.CaptureID)
	if got == nil {
		t.Fatal("capture not found")
	}
	if string(got.ReqBody) != `{"model":"m","messages":[]}` {
		t.Errorf("req body = %q", got.ReqBody)
	}
	if len(got.RespBody) != 0 {
		t.Errorf("resp body stored for failed request (len=%d); want none", len(got.RespBody))
	}
	if got.RespHeaders["Content-Type"] != "application/json" {
		t.Errorf("resp Content-Type = %q", got.RespHeaders["Content-Type"])
	}
}

func TestMetricsMonitor_RecordFailedRequestStatusFallback(t *testing.T) {
	// Non-JSON error body: ErrorMsg falls back to the HTTP status text.
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	copier.WriteHeader(http.StatusBadGateway)
	copier.Write([]byte("<html>upstream down</html>"))

	mm.record("m", hint.TaskChat, r, obs, captureAll, nil, nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].ErrorMsg != "502 Bad Gateway" {
		t.Errorf("error_msg = %q, want status text", entries[0].ErrorMsg)
	}
}

func TestMetricsMonitor_RecordFailedRequestCaptureDisabled(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0) // captures disabled
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	copier.WriteHeader(http.StatusInternalServerError)
	copier.Write([]byte(`{"error":"boom"}`))

	mm.record("m", hint.TaskChat, r, obs, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].HasCapture {
		t.Fatal("captures disabled, HasCapture should be false")
	}
	// ErrorMsg is independent of whether captures are enabled.
	if entries[0].ErrorMsg != "boom" {
		t.Errorf("error_msg = %q, want boom", entries[0].ErrorMsg)
	}
	if mm.getCaptureByID(entries[0].CaptureID) != nil {
		t.Fatal("no capture should be stored when disabled")
	}
}

func TestMetricsMonitor_RecordDecompressionFailureSetsErrorMsg(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	w := httptest.NewRecorder()
	copier, obs := newObservedWriter(w, r)
	copier.Header().Set("Content-Encoding", "gzip")
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte("not-really-gzip"))

	mm.record("m", hint.TaskChat, r, obs, captureAll, []byte("req"), nil)

	entries := metricsEntries(t, mm)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}
	if entries[0].ErrorMsg == "" {
		t.Fatal("expected ErrorMsg for decompression failure")
	}
	// Raw bytes must not be stored when the body could not be decoded.
	if entries[0].HasCapture {
		t.Fatal("decompression failure should not store a capture")
	}
}

func TestServer_ExtractErrorMessage(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai object", `{"error":{"message":"rate limited"}}`, "rate limited"},
		{"string error", `{"error":"bad request"}`, "bad request"},
		{"message field", `{"message":"nope"}`, "nope"},
		{"detail field", `{"detail":"oops"}`, "oops"},
		{"object error ignored", `{"error":{"code":42}}`, ""},
		{"no error", `{"usage":{}}`, ""},
		{"invalid json", `not-json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractErrorMessage([]byte(tc.body)); got != tc.want {
				t.Errorf("extractErrorMessage = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestServer_MetricsMiddleware_UpstreamAudioCaptureSkipsRespBody verifies that
// an /upstream/<model>/v1/audio/speech request uses the path-specific capture
// mask (headers only) rather than falling back to captureAll.
func TestServer_MetricsMiddleware_UpstreamAudioCaptureSkipsRespBody(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 5)
	cfg := config.Config{Models: map[string]config.ModelConfig{"m1": {}}}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("BINARY-AUDIO-DATA"))
	})
	handler := CreateMetricsMiddleware(mm, cfg)(inner)

	req := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/audio/speech", strings.NewReader(`{"model":"m1"}`))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	entries := metricsEntries(t, mm)
	if len(entries) == 0 {
		t.Fatal("no metrics recorded")
	}
	last := entries[len(entries)-1]
	if !last.HasCapture {
		t.Fatal("expected capture to be stored")
	}
	cap := mm.getCaptureByID(last.CaptureID)
	if cap == nil {
		t.Fatal("capture not found")
	}
	if len(cap.RespBody) != 0 {
		t.Errorf("RespBody stored for /upstream audio route (len=%d); want path-specific mask to skip body", len(cap.RespBody))
	}
	if len(cap.RespHeaders) == 0 {
		t.Error("RespHeaders not stored; want captureRespHeaders mask")
	}
}

func TestMetricsMonitor_RecordStoresHint(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	ctx, h := hint.New(httptest.NewRequest(http.MethodPost, "/", nil).Context())
	h.Route = hint.RoutePeer
	h.PeerID = "cloud"
	h.Upstream = hint.VLLM
	r := httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil).WithContext(ctx)

	copier, obs := newObservedWriter(httptest.NewRecorder(), r)
	copier.Header().Set("Content-Type", "application/json")
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"usage":{"prompt_tokens":10,"completion_tokens":20},"metrics":{"time_to_first_token_ms":100,"mean_itl_ms":20}}`))

	mm.record("m", hint.TaskEmbedding, r, obs, 0, nil, nil)

	entries := metricsEntries(t, mm)
	require.Len(t, entries, 1)
	e := entries[0]
	assert.Equal(t, string(hint.TaskEmbedding), e.Task)
	assert.Equal(t, string(hint.RoutePeer), e.Route)
	assert.Equal(t, "cloud", e.PeerID)
	// The vLLM hint selects the vLLM extractor, which reads metrics only.
	assert.InDelta(t, 50.0, e.Tokens.TokensPerSecond, 1e-9)
	assert.Equal(t, -1, e.Tokens.ReasoningTokens)
}

func TestMetricsMonitor_RecordHipfire(t *testing.T) {
	for _, upstream := range []hint.Upstream{hint.Hipfire, hint.Unknown} {
		for _, streaming := range []bool{false, true} {
			mm := newTestMetricsMonitor(t, nil, 10, 0)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			ctx, h := hint.New(r.Context())
			h.Upstream = upstream
			r = r.WithContext(ctx)
			body := `{"usage":{"prompt_tokens":12,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":4}},"timings":{"prefill_tok_s":200,"decode_tok_s":40}}`
			copier, obs := newObservedWriter(httptest.NewRecorder(), r)
			if streaming {
				copier.Header().Set("Content-Type", "text/event-stream")
				body = "data: " + body + "\n\ndata: [DONE]\n\n"
			} else {
				copier.Header().Set("Content-Type", "application/json")
			}
			copier.WriteHeader(http.StatusOK)
			copier.Write([]byte(body))
			mm.record("hipfire", hint.TaskChat, r, obs, 0, nil, nil)
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			tokens := entries[0].Tokens
			assert.Equal(t, 12, tokens.InputTokens)
			assert.Equal(t, 7, tokens.OutputTokens)
			assert.Equal(t, 4, tokens.CachedTokens)
			assert.Equal(t, 200.0, tokens.PromptPerSecond)
			assert.Equal(t, 40.0, tokens.TokensPerSecond)
		}
	}
}

func TestMetricsMonitor_RecordWithoutHint(t *testing.T) {
	mm := newTestMetricsMonitor(t, nil, 10, 0)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	copier, obs := newObservedWriter(httptest.NewRecorder(), r)
	copier.WriteHeader(http.StatusOK)
	copier.Write([]byte(`{"error":"boom"}`))

	mm.record("m", hint.TaskChat, r, obs, 0, nil, nil)

	entries := metricsEntries(t, mm)
	require.Len(t, entries, 1)
	assert.Equal(t, "chat", entries[0].Task)
	assert.Empty(t, entries[0].Route)
	assert.Empty(t, entries[0].PeerID)
}

func TestMetricsMonitor_NoCaptureHeaderFlag(t *testing.T) {
	record := func(header string, grants ...grant.Grant) ActivityLogEntry {
		mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if header != "" {
			r.Header.Set("X-Llama-Swap-No-Capture", header)
		}
		id := &auth.Identity{}
		for _, g := range grants {
			id.Grants().Set(g)
		}
		r = r.WithContext(auth.NewContext(r.Context(), id))

		copier, obs := newObservedWriter(httptest.NewRecorder(), r)
		copier.Header().Set("Content-Type", "application/json")
		copier.WriteHeader(http.StatusOK)
		copier.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
		mm.record("m", hint.TaskChat, r, obs, captureAll, []byte(`{}`), nil)
		entries := metricsEntries(t, mm)
		if len(entries) != 1 {
			t.Fatalf("want 1 entry, got %d", len(entries))
		}
		return entries[0]
	}

	if e := record("1", grant.AllowHeaderFlag("no-capture")); e.HasCapture {
		t.Error("granted no-capture flag still stored a capture")
	}
	if e := record("1"); !e.HasCapture {
		t.Error("no-capture flag without the grant must be ignored")
	}
	if e := record("false", grant.AllowHeaderFlag("no-capture")); !e.HasCapture {
		t.Error("no-capture: false must still capture")
	}
	if e := record("", grant.SkipCapture); e.HasCapture {
		t.Error("skipCapture grant still stored a capture")
	}
	if e := record("", grant.FullAccess...); !e.HasCapture {
		t.Error("full access must not include skipCapture")
	}
}

func TestMetricsMonitor_SuccessfulStatusCodes(t *testing.T) {
	for _, code := range []int{http.StatusCreated, http.StatusAccepted, http.StatusNoContent} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 5)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			copier, obs := newObservedWriter(httptest.NewRecorder(), r)
			copier.Header().Set("Content-Type", "application/json")
			copier.WriteHeader(code)
			var body string
			if code != http.StatusNoContent {
				body = `{"usage":{"prompt_tokens":12,"completion_tokens":7}}`
				_, err := io.WriteString(copier, body)
				require.NoError(t, err)
			}
			mm.record("m", hint.TaskChat, r, obs, captureAll, []byte("req"), nil)
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			entry := entries[0]
			assert.Equal(t, code, entry.RespStatusCode)
			assert.Equal(t, string(hint.StatusCompleted), entry.TaskStatus)
			assert.Empty(t, entry.ErrorMsg)
			if body != "" {
				assert.EqualValues(t, 7, entry.Tokens.OutputTokens)
			}
			got := mm.getCaptureByID(entry.CaptureID)
			require.NotNil(t, got)
			assert.Equal(t, "req", string(got.ReqBody))
			assert.Equal(t, body, string(got.RespBody))
		})
	}
}

func TestMetricsMonitor_SSEErrorFrame(t *testing.T) {
	const usage = "data: " + `{"usage":{"prompt_tokens":9,"completion_tokens":6}}` + "\n\n"
	const failure = "data: " + `{"error":{"message":"model stopped"}}` + "\n\n"
	for _, tc := range []struct {
		name, data, message string
		output              int
	}{
		{"loading", ": loading\n\n" + failure, "model stopped", 0},
		{"after usage", usage + failure, "model stopped", 6},
		{"recovered", failure + usage, "", 6},
		{"long error", "data: " + `{"error":"` + strings.Repeat("界", 168) + `"}` + "\n\n", strings.Repeat("界", 166) + "...", 0},
		{"ordinary content", "data: " + `{"choices":[{"delta":{"content":"error"}}]}` + "\n\n" + usage, "", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Models: map[string]config.ModelConfig{"m": {}}}
			mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 10, 0)
			body := tc.data + "data: [DONE]\n\n"
			h := CreateMetricsMiddleware(mm, cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hint.From(r.Context()).Route = hint.RouteLocal
				w.Header().Set("Content-Type", "text/event-stream")
				for i := range len(body) {
					_, err := io.WriteString(w, body[i:i+1])
					require.NoError(t, err)
				}
			}))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, chatRequest("m"))
			assert.Equal(t, body, w.Body.String())
			entries := metricsEntries(t, mm)
			require.Len(t, entries, 1)
			assert.Equal(t, http.StatusOK, entries[0].RespStatusCode)
			assert.Equal(t, tc.message, entries[0].ErrorMsg)
			status := hint.StatusCompleted
			if tc.message != "" {
				status = hint.StatusFailed
			}
			assert.Equal(t, string(status), entries[0].TaskStatus)
			assert.Equal(t, tc.output, entries[0].Tokens.OutputTokens)
		})
	}
}
