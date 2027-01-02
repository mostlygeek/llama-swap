package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

var errLoadingFailed = errors.New("model dispatch failed")

var loadingPaths = []string{
	"/v1/chat/completions",
}

func isLoadingPath(path string) bool {
	for _, p := range loadingPaths {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

type loadingWriter struct {
	hasWritten bool
	writer     http.ResponseWriter
	req        *http.Request
	ctx        context.Context
	logger     *logmon.Monitor
	modelName  string
	startTime  time.Time

	pendingMu     sync.Mutex
	pendingUpdate string

	// writeMu serializes writes to the underlying writer and guards released.
	// Once released is set, the streaming goroutine must not touch the writer
	// again — ServeHTTP has reclaimed it (to run the real handler or to return)
	// and writing/flushing a finalized response panics.
	writeMu  sync.Mutex
	released bool

	// closed by start when the goroutine finishes (after cleanup messages)
	done chan struct{}

	// test-only: closed when start enters its loop
	loopStarted chan struct{}
	// test-only: override the 1s tick interval
	tickDuration time.Duration
	// test-only: override character streaming speed (0 = no delay)
	charPerSecond float64
}

func newLoadingWriter(logger *logmon.Monitor, modelName string, w http.ResponseWriter, req *http.Request) *loadingWriter {
	s := &loadingWriter{
		writer:        w,
		req:           req,
		ctx:           req.Context(),
		logger:        logger,
		modelName:     modelName,
		startTime:     time.Now(),
		tickDuration:  750 * time.Millisecond,
		charPerSecond: 75,
		done:          make(chan struct{}),
	}

	s.Header().Set("Content-Type", "text/event-stream")
	s.Header().Set("Cache-Control", "no-cache")
	s.Header().Set("Connection", "keep-alive")
	s.WriteHeader(http.StatusOK)
	s.sendLine("━━━━━")
	s.sendLine(fmt.Sprintf("llama-swap loading model: %s", modelName))
	return s
}

func (s *loadingWriter) setUpdate(msg string) {
	s.pendingMu.Lock()
	s.pendingUpdate = msg
	s.pendingMu.Unlock()
}

func (s *loadingWriter) start(ctx context.Context) {
	defer close(s.done)

	defer func() {
		// Only announce success on handoff. A failed dispatch gets an
		// error frame instead, and a disconnected client gets no writes.
		if s.ctx.Err() != nil || context.Cause(ctx) == errLoadingFailed {
			return
		}
		duration := time.Since(s.startTime)
		s.sendData("\n")
		s.sendLine(fmt.Sprintf("Done! (%.2fs)", duration.Seconds()))
		s.sendLine("━━━━━")
		s.sendLine(" ")
	}()

	remarks := make([]string, len(loadingRemarks))
	copy(remarks, loadingRemarks)
	rand.Shuffle(len(remarks), func(i, j int) {
		remarks[i], remarks[j] = remarks[j], remarks[i]
	})
	ri := 0

	nextRemarkIn := time.Duration(2+rand.Intn(4)) * time.Second
	lastRemarkTime := time.Time{}

	ticker := time.NewTicker(s.tickDuration)
	defer ticker.Stop()

	if s.loopStarted != nil {
		close(s.loopStarted)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pendingMu.Lock()
			update := s.pendingUpdate
			s.pendingUpdate = ""
			s.pendingMu.Unlock()

			if update != "" {
				s.sendData("\n")
				s.sendInline(ctx, update)
				s.sendData(" ")
				lastRemarkTime = time.Now()
				nextRemarkIn = time.Duration(5+rand.Intn(5)) * time.Second
			} else if time.Since(lastRemarkTime) >= nextRemarkIn {
				remark := remarks[ri%len(remarks)]
				ri++
				s.sendData("\n")
				s.sendInline(ctx, remark)
				s.sendData(" ")
				lastRemarkTime = time.Now()
				nextRemarkIn = time.Duration(5+rand.Intn(5)) * time.Second
			} else {
				s.sendData(".")
			}
		}
	}
}

func (s *loadingWriter) waitForCompletion(timeout time.Duration) bool {
	if s.done == nil {
		return true
	}
	select {
	case <-s.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *loadingWriter) sendInline(ctx context.Context, text string) {
	chunkSize := 10
	if s.charPerSecond > 0 {
		chunkSize = max(3, int(s.charPerSecond)/15)
	}

	runes := []rune(text)
	for i := 0; i < len(runes); {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		end := min(i+chunkSize, len(runes))
		s.sendData(string(runes[i:end]))
		if end < len(runes) && s.charPerSecond > 0 {
			select {
			case <-ctx.Done():
				// Finish the current update without delaying the model's response.
				s.sendData(string(runes[end:]))
				return
			case <-time.After(time.Duration(float64(time.Second) * float64(end-i) / s.charPerSecond)):
			}
		}
		i = end
	}
}

// The opening and closing lines are on the path to the first upstream token.
func (s *loadingWriter) sendLine(line string) {
	s.sendData(line + "\n")
}

func (s *loadingWriter) sendData(data string) {
	type Delta struct {
		ReasoningContent string `json:"reasoning_content"`
	}
	type Choice struct {
		Index        int     `json:"index"`
		Delta        Delta   `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	}
	type SSEMessage struct {
		Object  string   `json:"object"`
		Choices []Choice `json:"choices"`
	}

	msg := SSEMessage{
		Object: "chat.completion.chunk",
		Choices: []Choice{
			{
				Delta: Delta{
					ReasoningContent: data,
				},
			},
		},
	}

	jsonData, err := json.Marshal(msg)
	if err != nil {
		s.logger.Errorf("<%s> Failed to marshal SSE message: %v", s.modelName, err)
		return
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Once ServeHTTP has reclaimed the writer (release), writing/flushing it
	// races the real handler or panics on a finalized response. Stop here.
	if s.released || s.ctx.Err() != nil {
		return
	}

	if _, err = fmt.Fprintf(s.writer, "data: %s\n\n", jsonData); err != nil {
		s.logger.Debugf("<%s> Failed to write SSE data (client likely disconnected): %v", s.modelName, err)
		return
	}
	if flusher, ok := s.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// sendError streams err to the client as a terminating SSE error frame
// followed by [DONE].
//
// Once the loading stream has committed its 200, a real status can no longer be
// sent: swaputil.SendError's WriteHeader is dropped and its JSON body lands in
// the stream as a bare line, which every SSE parser discards silently (the text
// before the first colon is read as an unknown field name). The client is left
// with a truncated stream, no [DONE], and no reason — the same
// failure-reported-as-success shape as #1029. Framing the error keeps it
// visible.
//
// The frame carries the same envelope as a non-streamed error body (#1038), so
// a client sees one error shape either way. The status only selects the
// envelope's type/code — 500 matches what this error would have been answered
// with had the stream not already committed a 200.
//
// Must be called before release, while writes still reach the client.
func (s *loadingWriter) sendError(err error) {
	jsonData := swaputil.NewErrorEnvelope(http.StatusInternalServerError, err.Error(), "").JSON()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.released {
		return
	}

	if _, werr := fmt.Fprintf(s.writer, "data: %s\n\ndata: [DONE]\n\n", jsonData); werr != nil {
		s.logger.Debugf("<%s> Failed to write SSE error (client likely disconnected): %v", s.modelName, werr)
		return
	}
	if flusher, ok := s.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// release fences the loadingWriter off from the underlying ResponseWriter.
// After it returns, the streaming goroutine will not write to or flush the
// writer again: any in-flight write completes under writeMu first, and later
// writes short-circuit on released. The caller can then safely hand the writer
// to the real handler or let ServeHTTP return without racing a finalized
// response (a use-after-return Flush panics on the recycled *bufio.Writer).
func (s *loadingWriter) release() {
	s.writeMu.Lock()
	s.released = true
	s.writeMu.Unlock()
}

func (s *loadingWriter) Header() http.Header {
	return s.writer.Header()
}

func (s *loadingWriter) Write(data []byte) (int, error) {
	return s.writer.Write(data)
}

func (s *loadingWriter) WriteHeader(statusCode int) {
	if s.hasWritten {
		return
	}
	s.hasWritten = true
	s.writer.WriteHeader(statusCode)
	s.Flush()
}

func (s *loadingWriter) Flush() {
	if flusher, ok := s.writer.(http.Flusher); ok {
		flusher.Flush()
	}
}

// loadingReply forwards a successful stream immediately. Once the loading
// prefix commits HTTP 200, a redirect or error can only be reported in-band.
type loadingReply struct {
	http.ResponseWriter
	status    int
	wrote     bool
	inComment bool
	hasField  bool
	aborted   bool
	jsonReply bool
	truncated bool
	body      []byte
}

func (r *loadingReply) WriteHeader(status int) {
	if r.status == 0 && !swaputil.IsInformationalStatus(status) {
		r.status = status
		// ReverseProxy appends the upstream content type after the
		// committed event-stream header.
		if types := r.Header().Values("Content-Type"); status < 300 && len(types) > 0 {
			media, _, _ := mime.ParseMediaType(types[len(types)-1])
			r.jsonReply = media == "application/json" || strings.HasSuffix(media, "+json")
		}
	}
}

// An upstream can send keepalive comments while the model starts, then
// close normally without ever sending an event. Inspect only that prefix.
// Both comments and line endings can span writes.
func (r *loadingReply) observePrefix(p []byte) {
	if r.hasField || len(p) == 0 {
		return
	}
	r.wrote = true
	for _, b := range p {
		switch b {
		case '\r', '\n':
			r.inComment = false
		case ':':
			r.inComment = true
		case ' ', '\t':
		default:
			if !r.inComment {
				r.hasField = true
				return
			}
		}
	}
}

func (r *loadingReply) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.WriteHeader(http.StatusOK)
	}
	if r.jsonReply && len(r.body) == 0 {
		// Some providers label actual SSE as JSON. Never hold back
		// those events until the end of the response.
		start := bytes.TrimSpace(p)
		if len(start) == 0 {
			return len(p), nil
		}
		r.jsonReply = start[0] == '{' || start[0] == '['
	}
	if r.status < 300 && !r.jsonReply {
		r.observePrefix(p)
		return r.ResponseWriter.Write(p)
	}
	if r.status >= 300 && r.status < 400 {
		// A redirect body is not a chat event.
		return len(p), nil
	}
	// Bound buffering for both unexpected JSON and upstream errors.
	const limit = 64 << 10
	n := min(len(p), limit-len(r.body))
	r.truncated = r.truncated || n < len(p)
	r.body = append(r.body, p[:n]...)
	return len(p), nil
}

// A truncated success was already streamed to the client. Buffered
// error responses have their own terminating error frame in finish.
func (r *loadingReply) MarkAborted() {
	if r.jsonReply {
		r.truncated = true
		return
	}
	if r.status < 300 {
		r.aborted = true
		if marker, ok := r.ResponseWriter.(swaputil.AbortMarker); ok {
			marker.MarkAborted()
		}
	}
}

func (r *loadingReply) Flush() {
	if r.status < 300 && !r.jsonReply {
		_ = http.NewResponseController(r.ResponseWriter).Flush()
	}
}

func (r *loadingReply) finish() {
	if r.hasField || r.aborted {
		return
	}
	if r.wrote {
		// A final comment may have no trailing newline.
		fmt.Fprint(r.ResponseWriter, "\n\n")
	}

	// Preserve upstream error fields, including provider-specific codes.
	// A pretty-printed JSON object must fit on a single data line.
	var envelope struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	var data []byte
	if r.jsonReply && len(r.body) > 0 {
		if !r.truncated {
			data = chatReplyEvent(r.body)
		}
		if data == nil {
			message := "upstream returned unexpected JSON instead of a chat stream"
			if r.truncated {
				message = "incomplete or oversized upstream JSON chat reply"
			}
			data = swaputil.NewErrorEnvelope(http.StatusBadGateway, message, "").JSON()
		}
	} else if r.status < 400 {
		// An implicit 200 or a bodyless success can also leave the client
		// with just the loading prefix, indistinguishable from a cut stream.
		status := r.status
		if status == 0 {
			status = http.StatusOK
		}
		message := fmt.Sprintf("upstream returned HTTP %d %s instead of a chat stream", status, http.StatusText(status))
		data = swaputil.NewErrorEnvelope(http.StatusBadGateway, message, "").JSON()
	} else if json.Unmarshal(r.body, &envelope) == nil && envelope.Error != nil && envelope.Error.Message != "" {
		data, _ = json.Marshal(json.RawMessage(r.body))
	} else {
		message := strings.TrimSpace(string(r.body))
		if message == "" {
			message = http.StatusText(r.status)
		}
		data = swaputil.NewErrorEnvelope(r.status, message, "").JSON()
	}
	fmt.Fprintf(r.ResponseWriter, "data: %s\n\ndata: [DONE]\n\n", data)
}

// A few servers answer a streaming request with a complete JSON response.
// The loading prefix already committed SSE. Preserve the reply as a single
// chat chunk, including usage, extra fields and tool call positions.
func chatReplyEvent(body []byte) []byte {
	var reply map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if !json.Valid(body) || decoder.Decode(&reply) != nil {
		return nil
	}
	if upstream, ok := reply["error"].(map[string]any); ok {
		if message, _ := upstream["message"].(string); message != "" {
			event, _ := json.Marshal(reply)
			return event
		}
	}
	choices, _ := reply["choices"].([]any)
	if len(choices) == 0 {
		return nil
	}
	for index, entry := range choices {
		choice, ok := entry.(map[string]any)
		if !ok {
			return nil
		}
		delta, ok := choice["delta"].(map[string]any)
		if !ok {
			delta, ok = choice["message"].(map[string]any)
			if !ok {
				return nil
			}
			choice["delta"] = delta
			delete(choice, "message")
		}
		if _, ok := choice["index"]; !ok {
			choice["index"] = index
		}
		calls, _ := delta["tool_calls"].([]any)
		for pos, raw := range calls {
			call, ok := raw.(map[string]any)
			if !ok {
				return nil
			}
			if _, ok := call["index"]; !ok {
				call["index"] = pos
			}
		}
	}
	reply["object"] = "chat.completion.chunk"
	event, _ := json.Marshal(reply)
	return event
}
