package router

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func TestLoadingWriter_SSEHeadersAndInitialMessage(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)

	if ct := lw.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type: want text/event-stream, got %q", ct)
	}
	if cc := lw.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control: want no-cache, got %q", cc)
	}
	if conn := lw.Header().Get("Connection"); conn != "keep-alive" {
		t.Errorf("Connection: want keep-alive, got %q", conn)
	}

	body := w.Body.String()
	if !strings.HasPrefix(body, "data: ") {
		t.Errorf("expected SSE data: prefix, got: %s", body)
	}

	content := extractStreamedContent(body)
	if !strings.Contains(content, "━━━━━\n") {
		t.Errorf("missing separator in streamed content: %q", content)
	}
	if !strings.Contains(content, "llama-swap loading model: test-model\n") {
		t.Errorf("missing initial message in streamed content: %q", content)
	}
}

func TestLoadingWriter_WriteHeaderOnce(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.WriteHeader(http.StatusCreated)

	if w.Code != http.StatusOK {
		t.Errorf("first WriteHeader: want %d, got %d", http.StatusOK, w.Code)
	}
}

func TestLoadingWriter_WritePassthrough(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.Write([]byte("hello"))
	lw.Flush()

	body := w.Body.String()
	if !strings.Contains(body, "hello") {
		t.Errorf("Write passthrough failed, body: %s", body)
	}
}

// TestLoadingWriter_SendError checks that an error arriving after the loading
// stream committed its 200 is delivered as a frame the client can parse, and
// terminates the stream. Writing it as a bare JSON line (what swaputil.SendError
// used to leave behind) is silently dropped by every SSE parser.
func TestLoadingWriter_SendError(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	before := w.Body.Len()
	lw.sendError(fmt.Errorf("upstream command exited prematurely"))
	chunk := w.Body.String()[before:]

	// Every line must be a well-formed SSE field, or an SSE parser drops it.
	for _, line := range strings.Split(strings.TrimRight(chunk, "\n"), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "data: ") {
			t.Errorf("line %q is not an SSE field; a parser would ignore it", line)
		}
	}

	// The frame must carry the same envelope as a non-streamed error body, so
	// clients do not need a second shape for streamed failures.
	var msg swaputil.ErrorEnvelope
	first, _, _ := strings.Cut(chunk, "\n")
	if err := json.Unmarshal([]byte(strings.TrimPrefix(first, "data: ")), &msg); err != nil {
		t.Fatalf("error frame is not JSON: %v (%q)", err, first)
	}
	if msg.Error.Message != "upstream command exited prematurely" {
		t.Errorf("message = %q, want the underlying error", msg.Error.Message)
	}
	want := swaputil.NewErrorEnvelope(http.StatusInternalServerError, "upstream command exited prematurely", "")
	if msg.Error.Type != want.Error.Type || msg.Error.Code != want.Error.Code || msg.Src != want.Src {
		t.Errorf("envelope = %+v, want the shared shape %+v", msg, want)
	}
	if !strings.HasSuffix(strings.TrimRight(chunk, "\n"), "data: [DONE]") {
		t.Errorf("stream not terminated with [DONE]: %q", chunk)
	}
}

// Once released, the streaming goroutine must not touch the writer — a write
// against a finalized response panics on the recycled *bufio.Writer.
func TestLoadingWriter_SendErrorAfterReleaseIsDropped(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.release()

	before := w.Body.Len()
	lw.sendError(fmt.Errorf("too late"))
	if w.Body.Len() != before {
		t.Errorf("sendError wrote %d bytes after release", w.Body.Len()-before)
	}
}

func TestLoadingWriter_ReadyWithoutAnimationDelay(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect=%t", disconnect), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logger := logmon.NewWriter(io.Discard)
				defer logger.Close()
				w := httptest.NewRecorder()
				client, disconnectClient := context.WithCancel(t.Context())
				defer disconnectClient()
				req := httptest.NewRequestWithContext(client, http.MethodPost, "/v1/chat/completions", nil)
				name := strings.Repeat("instruct-", 20)
				start := time.Now()
				lw := newLoadingWriter(logger, name, w, req)
				if time.Since(start) != 0 || !strings.Contains(extractStreamedContent(w.Body.String()), name+"\n") {
					t.Error("the full model name should be sent immediately")
				}

				lw.tickDuration = time.Second
				lw.charPerSecond = 1
				const update = "Queue position: #123"
				lw.setUpdate(update)
				ctx, ready := context.WithCancel(client)
				defer ready()
				go lw.start(ctx)
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				stopped := time.Now()
				if disconnect {
					disconnectClient()
				} else {
					ready()
				}
				<-lw.done
				if time.Since(stopped) != 0 {
					t.Error("still waiting on animation after cancellation")
				}
				got := extractStreamedContent(w.Body.String())
				if disconnect {
					if !strings.Contains(got, "Que") || strings.Contains(got, update) || strings.Contains(got, "Done!") {
						t.Error("expected only the in-flight part of the update")
					}
				} else if !strings.Contains(got, update) || strings.Count(got, "Done!") != 1 {
					t.Errorf("incomplete progress: %q", got)
				}
			})
		})
	}
}

func TestLoadingWriter_StartStopsOnCancel(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.tickDuration = 10 * time.Millisecond
	lw.loopStarted = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())

	go lw.start(ctx)
	<-lw.loopStarted
	cancel()

	if !lw.waitForCompletion(time.Second) {
		t.Fatal("waitForCompletion timed out")
	}

	body := w.Body.String()
	if !strings.Contains(body, "Done!") {
		t.Errorf("expected Done! message, body: %s", body)
	}
}

func TestLoadingWriter_StartShowsSetUpdate(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.tickDuration = 10 * time.Millisecond
	lw.charPerSecond = 0
	lw.loopStarted = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	go lw.start(ctx)
	<-lw.loopStarted

	lw.setUpdate("custom status message")
	time.Sleep(50 * time.Millisecond)
	cancel()

	if !lw.waitForCompletion(time.Second) {
		t.Fatal("waitForCompletion timed out")
	}

	body := w.Body.String()
	content := extractStreamedContent(body)
	if !strings.Contains(content, "custom status message") {
		t.Errorf("expected setUpdate message in output, got: %q", content)
	}
}

func TestLoadingWriter_SendDataFormat(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.sendData("hello world")

	body := w.Body.String()
	if !strings.Contains(body, `"reasoning_content":"hello world"`) {
		t.Errorf("expected reasoning_content in SSE data, body: %s", body)
	}
	if !strings.HasPrefix(body, "data: ") {
		t.Errorf("expected data: prefix, got: %s", body)
	}
}

// Clients that validate chat.completion.chunk frames, such as LiteLLM, fail on
// a choice without an index (#1413).
func TestLoadingWriter_SendDataIsChatCompletionChunk(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	before := w.Body.Len()
	lw.sendData("hello world")
	frame := strings.TrimSpace(strings.TrimPrefix(w.Body.String()[before:], "data: "))

	var msg struct {
		Object  string                       `json:"object"`
		Choices []map[string]json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal([]byte(frame), &msg); err != nil {
		t.Fatalf("frame is not JSON: %v (%q)", err, frame)
	}
	if msg.Object != "chat.completion.chunk" {
		t.Errorf("object = %q, want chat.completion.chunk", msg.Object)
	}
	if len(msg.Choices) != 1 {
		t.Fatalf("want 1 choice, got %d: %s", len(msg.Choices), frame)
	}
	if got := string(msg.Choices[0]["index"]); got != "0" {
		t.Errorf("choices[0].index = %q, want 0: %s", got, frame)
	}
	if got, ok := msg.Choices[0]["finish_reason"]; !ok || string(got) != "null" {
		t.Errorf("choices[0].finish_reason = %q (present: %v), want null: %s", got, ok, frame)
	}
}

func TestLoadingWriter_SendLine(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.charPerSecond = 0

	// Capture only the content from this sendLine call
	before := w.Body.Len()
	lw.sendLine("line content")
	after := w.Body.Len()
	chunkBody := w.Body.String()[before:after]

	content := extractStreamedContent(chunkBody)
	if content != "line content\n" {
		t.Errorf("expected complete streamed line, got: %q", content)
	}
}

func TestLoadingWriter_FlushesPeriodicallyDuringStatusUpdates(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	lw.tickDuration = 10 * time.Millisecond
	lw.charPerSecond = 0
	lw.loopStarted = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		lw.start(ctx)
		close(done)
	}()

	<-lw.loopStarted
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	body := w.Body.String()
	lines := countSSEMessages(body)
	if lines < 2 {
		t.Errorf("expected multiple SSE messages from periodic updates, got %d", lines)
	}
}

func TestLoadingWriter_ReqStored(t *testing.T) {
	logger := logmon.NewWriter(io.Discard)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	lw := newLoadingWriter(logger, "test-model", w, req)
	if lw.req != req {
		t.Fatal("req not stored")
	}
}

func TestIsLoadingPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/v1/chat/completions", true},
		{"/v1/chat/completions/extra", true},
		{"/v1/completions", false},
		{"/v1/embeddings", false},
		{"/health", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := isLoadingPath(tt.path); got != tt.want {
				t.Errorf("isLoadingPath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func countSSEMessages(s string) int {
	scanner := bufio.NewScanner(strings.NewReader(s))
	count := 0
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			count++
		}
	}
	return count
}

func extractStreamedContent(body string) string {
	var result strings.Builder
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		jsonData := strings.TrimPrefix(line, "data: ")
		var msg struct {
			Choices []struct {
				Delta struct {
					ReasoningContent string `json:"reasoning_content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(jsonData), &msg); err != nil {
			continue
		}
		if len(msg.Choices) > 0 {
			result.WriteString(msg.Choices[0].Delta.ReasoningContent)
		}
	}
	return result.String()
}

func TestLoadingReply_JSONAfterLoading(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"reply", `{"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"completion_tokens":7}}`, `"delta":{"content":"hello","role":"assistant"}`},
		{"tool calls", `{"choices":[{"message":{"tool_calls":[{"id":"one"},{"id":"two"}]}}]}`, `"id":"two","index":1`},
		{"provider error", `{"error":{"message":"capacity","code":"busy"}}`, `"code":"busy"`},
		{"unknown", `{"reply":"opaque"}`, `"error":`},
		{"too large", `{"choices":[{"message":{"content":"` + strings.Repeat("a", 70<<10) + `"}}]}`, `"error":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set("Content-Type", "text/event-stream")
			r := &loadingReply{ResponseWriter: w}
			// ReverseProxy appends the upstream type after the committed SSE type.
			r.Header().Add("Content-Type", "application/json; charset=utf-8")
			r.WriteHeader(http.StatusOK)
			io.WriteString(r, "  \n")
			for i := 0; i < len(tc.body); i += 13 {
				io.WriteString(r, tc.body[i:min(i+13, len(tc.body))])
			}
			r.finish()
			frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
			if len(frames) != 2 || frames[1] != "data: [DONE]" || !strings.HasPrefix(frames[0], "data: ") ||
				!json.Valid([]byte(strings.TrimPrefix(frames[0], "data: "))) || !strings.Contains(frames[0], tc.want) {
				t.Fatalf("unexpected chat event: %.180s", w.Body.String())
			}
		})
	}
	// Some streaming providers also advertise JSON. Keep those streams live.
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	r := &loadingReply{ResponseWriter: w}
	r.WriteHeader(http.StatusOK)
	const first = "data: {\"choices\":[]}\n\n"
	io.WriteString(r, first)
	r.Flush()
	if !w.Flushed || w.Body.String() != first {
		t.Fatal("stream buffered as JSON")
	}
}

func TestLoadingReply_Keepalives(t *testing.T) {
	const done = "data: [DONE]\n\n"
	for _, prefix := range []string{" \t\n ", ": ping\n\n", ": still waiting", ": a\r\n:\r\n\r\n", ":\n: keep alive\n"} {
		for _, event := range []string{"", done, "data: hi\n\n", "event: started\n", "data: partial"} {
			w := httptest.NewRecorder()
			r := &loadingReply{ResponseWriter: w}
			r.WriteHeader(http.StatusOK)
			input := prefix
			if event != "" {
				input += "\n\n" + event
			}
			for i := 0; i < len(input); i++ {
				if n, err := r.Write([]byte(input[i : i+1])); n != 1 || err != nil {
					t.Fatalf("write %d: %d, %v", i, n, err)
				}
			}
			r.Flush()
			if !w.Flushed || w.Body.String() != input || len(r.body) != 0 {
				t.Fatalf("delayed or changed stream %q", input)
			}
			r.finish()
			got := w.Body.String()
			if event != "" {
				if got != input {
					t.Errorf("changed stream %q to %q", input, got)
				}
				continue
			}
			var envelope swaputil.ErrorEnvelope
			_, eventData, ok := strings.Cut(got, "\ndata: ")
			data, end, _ := strings.Cut(eventData, "\n\n")
			if !ok || json.Unmarshal([]byte(data), &envelope) != nil || envelope.Error.Message == "" || end != done {
				t.Errorf("keepalives left the loading stream unfinished: %q", got)
			}
		}
	}

	w := httptest.NewRecorder()
	r := &loadingReply{ResponseWriter: w}
	io.WriteString(r, ": ping\n\n")
	if marker, ok := any(r).(swaputil.AbortMarker); ok {
		marker.MarkAborted()
	}
	r.finish()
	if w.Body.String() != ": ping\n\n" {
		t.Fatal("a broken upstream stream must stay incomplete")
	}
}

func TestLoadingReply_ImplicitStatus(t *testing.T) {
	for _, data := range []string{"", "data: ok\n\ndata: [DONE]\n\n"} {
		w := httptest.NewRecorder()
		r := &loadingReply{ResponseWriter: w}
		r.WriteHeader(http.StatusEarlyHints)
		r.Write(nil)
		if data != "" {
			io.WriteString(r, data)
		}
		r.finish()
		if data != "" && w.Body.String() != data {
			t.Fatalf("stream changed: %q", w.Body.String())
		}
		if data == "" && (!strings.Contains(w.Body.String(), "HTTP 200 OK") || strings.Count(w.Body.String(), "[DONE]") != 1) {
			t.Fatalf("empty reply left the loading stream incomplete: %q", w.Body.String())
		}
	}
}

func TestLoadingReply_BoundsErrorAndFlushesSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	r := &loadingReply{ResponseWriter: w}
	r.WriteHeader(http.StatusEarlyHints)
	r.WriteHeader(http.StatusBadGateway)
	large := strings.Repeat("backend error\n", 10000)
	n, err := io.WriteString(r, large)
	if err != nil || n != len(large) || len(r.body) > 64<<10 || w.Body.Len() != 0 {
		t.Fatalf("error response: wrote=%d err=%v buffered=%d forwarded=%d", n, err, len(r.body), w.Body.Len())
	}
	r.finish()
	frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	if len(frames) != 2 || !json.Valid([]byte(strings.TrimPrefix(frames[0], "data: "))) || frames[1] != "data: [DONE]" {
		t.Fatal("expected one JSON error event and DONE")
	}

	w = httptest.NewRecorder()
	r = &loadingReply{ResponseWriter: w}
	r.WriteHeader(http.StatusOK)
	fmt.Fprint(r, "data: first\n\n")
	r.Flush()
	if !w.Flushed || w.Body.String() != "data: first\n\n" || len(r.body) != 0 {
		t.Fatal("a successful stream must reach the client immediately")
	}
}

func TestLoadingReply_AbortedJSON(t *testing.T) {
	w := &abortRecorder{ResponseRecorder: httptest.NewRecorder()}
	w.Header().Set("Content-Type", "application/json")
	r := &loadingReply{ResponseWriter: w}
	r.WriteHeader(http.StatusOK)
	io.WriteString(r, `{"choices":[`)
	swaputil.MarkAborted(r)
	r.finish()
	if !w.aborted {
		t.Error("interrupted JSON reply was recorded as successful")
	}
	if got := w.Body.String(); !strings.Contains(got, "incomplete or oversized") || strings.Count(got, "[DONE]") != 1 {
		t.Fatalf("expected one terminating error frame, got %q", got)
	}
}
