package server

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
	"github.com/tidwall/gjson"
)

type TokenMetrics = store.TokenMetrics
type ActivityLogEntry = store.ActivityLogEntry

// ActivityLogEvent carries a single activity log entry to event subscribers.
type ActivityLogEvent struct {
	Metrics ActivityLogEntry
}

func (e ActivityLogEvent) Type() uint32 {
	return swaputil.ActivityLogEventID
}

// metricsMonitor parses upstream responses for token statistics, stores
// activity in a store, and (when captures are enabled) stores
// zstd+CBOR-compressed request/response captures in the store's captures
// database.
type metricsMonitor struct {
	store           store.Store
	maxMetrics      int
	maxCaptureBytes int64
	logger          *logmon.Monitor
	enableCaptures  bool
}

func newMetricsMonitor(logger *logmon.Monitor, maxMetrics int, captureBufferMB int, st store.Store) *metricsMonitor {
	if maxMetrics <= 0 {
		maxMetrics = 1000
	}
	mm := &metricsMonitor{
		logger:          logger,
		store:           st,
		maxMetrics:      maxMetrics,
		enableCaptures:  captureBufferMB > 0,
		maxCaptureBytes: int64(captureBufferMB) * 1024 * 1024,
	}
	return mm
}

// queueMetrics persists a metric and returns the store-assigned row. It
// deliberately does not take the request context: record runs after the
// handler returns, and an aborted request (canceled context) must still be
// recorded — that is exactly when the error entry matters.
func (mp *metricsMonitor) queueMetrics(metric ActivityLogEntry) (ActivityLogEntry, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stored, err := mp.store.Activity().Insert(ctx, metric)
	if err != nil {
		mp.warnf("failed to persist activity metric: %v", err)
		return ActivityLogEntry{}, false
	}
	// Only in-memory stores need insert-time pruning: a disk store keeps its
	// full history (the point of store.path). Pruning a disk store here
	// would silently truncate persisted activity to maxMetrics.
	if mp.store.IsInMemory() {
		if err := mp.store.Activity().Prune(ctx, mp.maxMetrics); err != nil {
			mp.warnf("failed to prune activity metrics: %v", err)
		}
	}
	return stored, true
}

// emitMetric publishes an ActivityLogEvent for the given metric.
func (mp *metricsMonitor) emitMetric(metric ActivityLogEntry) {
	event.Emit(ActivityLogEvent{Metrics: metric})
}

// overlayCaptureState fills the capture view-state fields on a page of
// activity rows. HasCapture is true when the row's capture is still stored
// (captures are pruned by size). Pinned marks rows the user flagged to
// survive pruning.
func (mp *metricsMonitor) overlayCaptureState(ctx context.Context, entries []ActivityLogEntry) {
	var ids []string
	for i := range entries {
		if entries[i].CaptureID != "" {
			ids = append(ids, entries[i].CaptureID)
		}
	}
	found := map[string]bool{}
	if len(ids) > 0 {
		var err error
		found, err = mp.store.Captures().Has(ctx, ids)
		if err != nil {
			mp.warnf("failed to check stored captures: %v", err)
			found = map[string]bool{}
		}
	}
	pinned, err := mp.store.Captures().PinnedIDs(ctx)
	if err != nil {
		mp.warnf("failed to list pinned captures: %v", err)
		pinned = map[string]bool{}
	}
	for i := range entries {
		entries[i].HasCapture = entries[i].CaptureID != "" && found[entries[i].CaptureID]
		entries[i].Pinned = pinned[entries[i].CaptureID]
	}
}

func (mp *metricsMonitor) warnf(format string, args ...any) {
	if mp.logger != nil {
		mp.logger.Warnf(format, args...)
	}
}

func (mp *metricsMonitor) debugf(format string, args ...any) {
	if mp.logger != nil {
		mp.logger.Debugf(format, args...)
	}
}

func (mp *metricsMonitor) Close() error {
	return nil
}

// activitySource returns connection metadata for activity records. It
// prefers the X-Forwarded-For/X-Real-IP headers (prefixed with "xff:" since
// a proxy header is client-supplied and can be spoofed), and finally the raw
// connection address.
func activitySource(r *http.Request) string {
	if source, ok := tailcat.SourceFromContext(r.Context()); ok {
		return source
	}
	if ip, ok := forwardedIP(r); ok {
		return "xff:" + ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return "ip:" + host
}

// record parses a completed response body and stores/emits an activity entry.
// Successful requests store a zstd+CBOR capture (when enabled) with cf
// controlling which parts are retained. Failed (non-200) requests capture the
// request only and set ErrorMsg to a description of the failure, so the error
// can be inspected without storing unreadable raw response bytes. reqBody and
// reqHeaders are the request data buffered before dispatch.
func (mp *metricsMonitor) record(modelID, task string, r *http.Request, recorder *responseBodyCopier, cf captureFields, reqBody []byte, reqHeaders map[string]string) {
	tm := ActivityLogEntry{
		Timestamp:       time.Now(),
		Model:           modelID,
		Task:            task,
		ReqPath:         r.URL.Path,
		RespContentType: recorder.Header().Get("Content-Type"),
		RespStatusCode:  recorder.Status(),
		DurationMs:      int(time.Since(recorder.StartTime()).Milliseconds()),
	}
	// The router or peer proxy filled the hint while dispatching.
	if h := hint.From(r.Context()); h != nil {
		tm.Route = string(h.Route)
		tm.PeerID = h.PeerID
	}
	tm.Src = activitySource(r)

	if ctxData, ok := swaputil.ReadContext(r.Context()); ok && len(ctxData.Metadata) > 0 {
		tm.Metadata = make(map[string]string, len(ctxData.Metadata))
		for k, v := range ctxData.Metadata {
			tm.Metadata[k] = v
		}
	}
	if selectorID := selectorFromContext(r.Context()); selectorID != "" {
		if tm.Metadata == nil {
			tm.Metadata = make(map[string]string)
		}
		tm.Metadata["selector"] = selectorID
	}

	queueAndEmit := func() {
		stored, ok := mp.queueMetrics(tm)
		if !ok {
			return
		}
		tm = stored
		mp.emitMetric(tm)
	}

	// A client that hangs up is normal traffic, not a server fault: record the
	// entry so the abort is visible, but at debug level and without the
	// synthesized upstream error message the failure path below would attach.
	// No capture is stored — there is no response to inspect, and a client
	// retrying in a loop would otherwise flood the capture store. See #1029.
	if recorder.Status() == swaputil.StatusClientClosedRequest {
		mp.debugf("metrics: client disconnected before response, path=%s", r.URL.Path)
		tm.ErrorMsg = "client disconnected before response"
		queueAndEmit()
		return
	}

	if recorder.Status() != http.StatusOK {
		mp.logger.Warnf("non-200 response, recording partial metrics: status=%d, path=%s", recorder.Status(), r.URL.Path)
		decoded, decErr := mp.decodeResponseBody(recorder, r.URL.Path)
		tm.ErrorMsg = failedErrorMessage(recorder.Status(), decoded, decErr)
		// Capture before queueing so the activity row is stored with its
		// capture ID. Only the request is captured; the failure is surfaced
		// via ErrorMsg rather than storing the (possibly undisplayable)
		// response body.
		tm.HasCapture = mp.storeCapture(&tm, r, recorder, cf&^captureRespBody, reqBody, reqHeaders, nil)
		stored, ok := mp.queueMetrics(tm)
		if !ok {
			return
		}
		tm = stored
		mp.emitMetric(tm)
		return
	}

	body := recorder.body.Bytes()
	if len(body) == 0 {
		mp.logger.Warn("metrics: empty body, recording minimal metrics")
		queueAndEmit()
		return
	}

	if encoding := recorder.Header().Get("Content-Encoding"); encoding != "" {
		decoded, err := decompressBody(body, encoding)
		if err != nil {
			mp.logger.Warnf("metrics: decompression failed: %v, path=%s, recording minimal metrics", err, r.URL.Path)
			tm.ErrorMsg = fmt.Sprintf("response decompression failed: %v", err)
			queueAndEmit()
			return
		}
		body = decoded
	}

	if strings.Contains(recorder.Header().Get("Content-Type"), "text/event-stream") {
		if parsed, err := processStreamingResponse(modelID, recorder.StartTime(), body); err != nil {
			mp.logger.Warnf("error processing streaming response: %v, path=%s, recording minimal metrics", err, r.URL.Path)
		} else {
			tm.Tokens = parsed.Tokens
			tm.DurationMs = parsed.DurationMs
		}
	} else if hasJSONBody(recorder.Header().Get("Content-Type")) && gjson.ValidBytes(body) {
		parsed := gjson.ParseBytes(body)
		usage := parsed.Get("usage")
		timings := parsed.Get("timings")
		responseMetrics := parsed.Get("metrics")

		// /infill responses are arrays; timings live in the last element (#463).
		if strings.HasPrefix(r.URL.Path, "/infill") {
			if arr := parsed.Array(); len(arr) > 0 {
				timings = arr[len(arr)-1].Get("timings")
			}
		}

		if usage.Exists() || timings.Exists() || responseMetrics.Exists() {
			if parsedMetrics, err := parseMetrics(modelID, recorder.StartTime(), usage, timings, responseMetrics); err != nil {
				mp.logger.Warnf("error parsing metrics: %v, path=%s, recording minimal metrics", err, r.URL.Path)
			} else {
				tm.Tokens = parsedMetrics.Tokens
				tm.DurationMs = parsedMetrics.DurationMs
			}
		}
	} else if !hasJSONBody(recorder.Header().Get("Content-Type")) {
		// Explicitly non-JSON responses (audio/speech, image bytes) carry no
		// token usage; record minimal metrics without an invalid-JSON
		// warning (upstream #1393, #1386).
		mp.debugf("metrics: non-JSON response (content-type %q), path=%s, recording minimal metrics",
			recorder.Header().Get("Content-Type"), r.URL.Path)
	} else {
		mp.logger.Warnf("metrics: invalid JSON in response body path=%s, recording minimal metrics", r.URL.Path)
	}

	// Capture before queueing so the activity row is stored with its
	// capture ID.
	tm.HasCapture = mp.storeCapture(&tm, r, recorder, cf, reqBody, reqHeaders, body)
	stored, ok := mp.queueMetrics(tm)
	if !ok {
		return
	}
	tm = stored
	mp.emitMetric(tm)
}

// storeCapture assembles a ReqRespCapture for the entry, honoring the
// captureFields mask, and stores it in the captures database when captures
// are enabled. body is the response body to capture (already decompressed by
// the caller); pass nil to omit it. Sets entry.CaptureID and returns true if
// a capture was stored.
func (mp *metricsMonitor) storeCapture(entry *ActivityLogEntry, r *http.Request, recorder *responseBodyCopier, cf captureFields, reqBody []byte, reqHeaders map[string]string, body []byte) bool {
	if !mp.enableCaptures {
		return false
	}
	capture := ReqRespCapture{
		ID:         store.NewCaptureID(entry.Timestamp),
		ReqPath:    r.URL.Path,
		ReqHeaders: reqHeaders,
	}
	if cf&captureReqBody != 0 {
		capture.ReqBody = reqBody
	}
	if cf&captureRespHeaders != 0 {
		capture.RespHeaders = headerMap(recorder.Header())
		redactHeaders(capture.RespHeaders)
		delete(capture.RespHeaders, "Content-Encoding")
	}
	if cf&captureRespBody != 0 {
		capture.RespBody = body
	}
	return mp.addCapture(entry, capture)
}

// decodeResponseBody returns the buffered response body, decompressing it when
// the upstream set a Content-Encoding we recognize. On decompression failure it
// logs a warning and returns an error so the caller can record a description
// (via ErrorMsg) instead of storing unreadable raw bytes.
func (mp *metricsMonitor) decodeResponseBody(recorder *responseBodyCopier, path string) ([]byte, error) {
	body := recorder.body.Bytes()
	if len(body) == 0 {
		return nil, nil
	}
	encoding := recorder.Header().Get("Content-Encoding")
	if encoding == "" {
		return body, nil
	}
	decoded, err := decompressBody(body, encoding)
	if err != nil {
		mp.logger.Warnf("metrics: response decompression failed: %v, path=%s", err, path)
		return nil, err
	}
	return decoded, nil
}

// errorMessagePaths lists JSON paths where a human-readable error message can
// live across OpenAI- and llama.cpp-style error responses.
var errorMessagePaths = []string{"error.message", "error", "message", "detail"}

// extractErrorMessage pulls a human-readable error string from a JSON error
// response. Returns "" if no message is found or the body is not valid JSON.
func extractErrorMessage(body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	parsed := gjson.ParseBytes(body)
	for _, path := range errorMessagePaths {
		v := parsed.Get(path)
		if v.Exists() && v.Type == gjson.String {
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

// failedErrorMessage builds a human-readable description for a non-200 response.
// It prefers an error message parsed from the (decompressed) body and falls back
// to the HTTP status text. A non-nil decErr indicates the body could not be
// decoded, in which case the decode error is described instead.
func failedErrorMessage(status int, body []byte, decErr error) string {
	const maxLen = 500
	if decErr != nil {
		return fmt.Sprintf("response decode failed: %v", decErr)
	}
	if msg := extractErrorMessage(body); msg != "" {
		if len(msg) > maxLen {
			msg = msg[:maxLen] + "..."
		}
		return msg
	}
	if text := http.StatusText(status); text != "" {
		return fmt.Sprintf("%d %s", status, text)
	}
	return fmt.Sprintf("HTTP %d", status)
}

// usagePaths lists the JSON paths where a per-event usage object can live.
var usagePaths = []string{"usage", "response.usage", "message.usage"}

// extractUsageTokens reads input/output/cached token counts from a usage
// gjson.Result, handling the field-name differences across endpoints.
func extractUsageTokens(usage gjson.Result) (input, output, cached int64, ok bool) {
	cached = -1
	if !usage.Exists() {
		return
	}

	if v := usage.Get("prompt_tokens"); v.Exists() {
		input = v.Int()
		ok = true
	} else if v := usage.Get("input_tokens"); v.Exists() {
		input = v.Int()
		ok = true
	}

	if v := usage.Get("completion_tokens"); v.Exists() {
		output = v.Int()
		ok = true
	} else if v := usage.Get("output_tokens"); v.Exists() {
		output = v.Int()
		ok = true
	}

	if v := usage.Get("cache_read_input_tokens"); v.Exists() {
		cached = v.Int()
		ok = true
	} else if v := usage.Get("input_tokens_details.cached_tokens"); v.Exists() {
		cached = v.Int()
		ok = true
	} else if v := usage.Get("prompt_tokens_details.cached_tokens"); v.Exists() {
		cached = v.Int()
		ok = true
	}
	return
}

func processStreamingResponse(modelID string, start time.Time, body []byte) (ActivityLogEntry, error) {
	var (
		inputTokens, outputTokens int64
		cachedTokens              int64 = -1
		hasAny                    bool
		usage                     gjson.Result
		timings                   gjson.Result
		responseMetrics           gjson.Result
	)

	prefix := []byte("data:")
	for offset := 0; offset < len(body); {
		nl := bytes.IndexByte(body[offset:], '\n')
		var line []byte
		if nl == -1 {
			line = body[offset:]
			offset = len(body)
		} else {
			line = body[offset : offset+nl]
			offset += nl + 1
		}

		line = bytes.TrimSpace(line)
		if len(line) == 0 || !bytes.HasPrefix(line, prefix) {
			continue
		}
		data := bytes.TrimSpace(line[len(prefix):])
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if !gjson.ValidBytes(data) {
			continue
		}
		parsed := gjson.ParseBytes(data)

		for _, path := range usagePaths {
			u := parsed.Get(path)
			if !u.Exists() {
				continue
			}
			i, o, c, ok := extractUsageTokens(u)
			if !ok {
				continue
			}
			hasAny = true
			if i > 0 {
				inputTokens = i
			}
			if o > 0 {
				outputTokens = o
			}
			if c >= 0 {
				cachedTokens = c
			}
			// Remember the last usage block so buildMetrics can read the
			// backend rates it embeds there.
			usage = u
		}
		if t := parsed.Get("timings"); t.Exists() {
			timings = t
			hasAny = true
		}
		if m := parsed.Get("metrics"); m.Exists() {
			responseMetrics = m
			hasAny = true
		}
	}

	if !hasAny {
		return ActivityLogEntry{}, fmt.Errorf("no valid JSON data found in stream")
	}

	return buildMetrics(modelID, start, inputTokens, outputTokens, cachedTokens, usage, timings, responseMetrics), nil
}

func parseMetrics(modelID string, start time.Time, usage, timings, responseMetrics gjson.Result) (ActivityLogEntry, error) {
	input, output, cached, _ := extractUsageTokens(usage)
	return buildMetrics(modelID, start, input, output, cached, usage, timings, responseMetrics), nil
}

// buildMetrics composes an ActivityLogEntry from accumulated token counts and
// optional llama-server timings (which override input/output and provide rates)
// or vLLM response metrics (rates and speculative decoding counters). TabbyAPI
// and oMLX embed rates in the usage block, which supplies base rates
// when timings and metrics are absent.
func buildMetrics(modelID string, start time.Time, inputTokens, outputTokens, cachedTokens int64, usage, timings, responseMetrics gjson.Result) ActivityLogEntry {
	wallDurationMs := int(time.Since(start).Milliseconds())
	durationMs := wallDurationMs
	tokensPerSecond := -1.0
	promptPerSecond := -1.0
	draftTokens := -1
	draftAccTokens := -1

	// TabbyAPI reports prompt/completion rates and total time inside its usage
	// block. These are base values that llama-server timings and vLLM metrics
	// override when present.
	if usage.Exists() {
		if v := usage.Get("prompt_tokens_per_sec"); v.Exists() && v.Type != gjson.Null {
			promptPerSecond = v.Float()
		} else if v := usage.Get("prompt_tokens_per_second"); v.Type == gjson.Number {
			// oMLX reports prompt throughput using the long-form suffix.
			promptPerSecond = v.Float()
		} else if v := usage.Get("prefill_speed_tps"); v.Type == gjson.Number && v.Float() >= 0 {
			// FastFlowLM reports throughput rates in its usage block
			// (upstream #1369). Existing timing formats keep precedence.
			promptPerSecond = v.Float()
		}
		if v := usage.Get("completion_tokens_per_sec"); v.Exists() && v.Type != gjson.Null {
			tokensPerSecond = v.Float()
		} else if v := usage.Get("generation_tokens_per_second"); v.Type == gjson.Number {
			// oMLX calls completion throughput generation throughput.
			tokensPerSecond = v.Float()
		} else if v := usage.Get("decoding_speed_tps"); v.Type == gjson.Number && v.Float() >= 0 {
			tokensPerSecond = v.Float()
		}
		if v := usage.Get("total_time"); v.Exists() {
			if totalTimeMs := int(v.Float() * 1000); totalTimeMs > durationMs {
				durationMs = totalTimeMs
			}
		}
	}

	// The llama-server timings block only applies to llama-server-shaped
	// timings objects. Other upstreams (hipfire #1288, 1Cat-vLLM #1377) put
	// their own fields in a top-level timings block; without the shape gate
	// the reads below would clobber token counts with zeros.
	llamaTimings := timings.Get("prompt_n").Exists() ||
		timings.Get("predicted_per_second").Exists() ||
		timings.Get("prompt_ms").Exists()
	if timings.Exists() && llamaTimings {
		inputTokens = timings.Get("prompt_n").Int()
		outputTokens = timings.Get("predicted_n").Int()
		promptPerSecond = timings.Get("prompt_per_second").Float()
		tokensPerSecond = timings.Get("predicted_per_second").Float()
		timingsDurationMs := int(timings.Get("prompt_ms").Float() + timings.Get("predicted_ms").Float())
		if timingsDurationMs > durationMs {
			durationMs = timingsDurationMs
		}
		if cachedValue := timings.Get("cache_n"); cachedValue.Exists() {
			cachedTokens = cachedValue.Int()
		}
		if timings.Get("draft_n").Exists() && timings.Get("draft_n_accepted").Exists() {
			draftTokens = int(timings.Get("draft_n").Int())
			draftAccTokens = int(timings.Get("draft_n_accepted").Int())
		}
	}
	// vLLM reports speculative decoding counts under metrics.speculative_decoding
	// when started with --per-request-spec-decode-metrics (#1032). Both counters
	// are required so the acceptance rate is never derived from a half-filled
	// object.
	if spec := responseMetrics.Get("speculative_decoding"); spec.Exists() {
		drafted := spec.Get("num_draft_tokens")
		accepted := spec.Get("num_accepted_draft_tokens")
		if drafted.Exists() && accepted.Exists() {
			draftTokens = int(drafted.Int())
			draftAccTokens = int(accepted.Int())
		}
	}
	// Hipfire reports explicit rates and a latency in the timings block
	// (upstream #1288). They override the llama-server timings reads and are
	// in turn overridden by vLLM metrics below. decode_tok_s excludes
	// prefill; latency_ms raises the recorded duration when it is longer.
	if timings.Get("prefill_tok_s").Type == gjson.Number && timings.Get("prefill_tok_s").Float() >= 0 {
		promptPerSecond = timings.Get("prefill_tok_s").Float()
	}
	if timings.Get("decode_tok_s").Type == gjson.Number && timings.Get("decode_tok_s").Float() >= 0 {
		tokensPerSecond = timings.Get("decode_tok_s").Float()
	}
	if latency := timings.Get("latency_ms"); latency.Type == gjson.Number && latency.Float() > float64(durationMs) {
		durationMs = int(latency.Float())
	}
	if timeToFirstToken := responseMetrics.Get("time_to_first_token_ms"); timeToFirstToken.Exists() && timeToFirstToken.Float() > 0 {
		cachedForRate := cachedTokens
		if cachedForRate < 0 {
			cachedForRate = 0
		}
		promptPerSecond = float64(inputTokens-cachedForRate) / (timeToFirstToken.Float() / 1000)
	}
	if meanInterTokenLatency := responseMetrics.Get("mean_itl_ms"); meanInterTokenLatency.Exists() && meanInterTokenLatency.Float() > 0 {
		tokensPerSecond = 1000 / meanInterTokenLatency.Float()
	}
	// 1Cat-vLLM nests a phase-duration block (in seconds) under usage.timings
	// (upstream #1377). It is the rate fallback for responses with no
	// top-level metrics object: prompt rate is the uncached prompt tokens
	// over prefill_s, generation rate the output tokens over decode_s. Only
	// values still unknown are replaced, so metrics wins when both exist.
	if timingsBlock := usage.Get("timings"); timingsBlock.IsObject() {
		if promptPerSecond < 0 {
			if secs := timingsBlock.Get("prefill_s").Float(); secs > 0 {
				// Uncached prompt tokens over the prefill time; a bad
				// upstream reporting cached > prompt must not yield a
				// negative rate.
				uncached := max(inputTokens-max(cachedTokens, 0), 0)
				if rate := float64(uncached) / secs; !math.IsNaN(rate) && !math.IsInf(rate, 0) {
					promptPerSecond = rate
				}
			}
		}
		if tokensPerSecond < 0 {
			if secs := timingsBlock.Get("decode_s").Float(); secs > 0 && outputTokens > 0 {
				tokensPerSecond = float64(outputTokens) / secs
			}
		}
	}

	// Embedding and rerank requests generate no output tokens and carry no
	// backend rates, so fall back to the wall-clock duration to supply the
	// prompt rate — Activity then shows a prefill speed instead of "unknown".
	if promptPerSecond < 0 && outputTokens == 0 && inputTokens > 0 && wallDurationMs > 0 {
		promptPerSecond = float64(inputTokens) / (float64(wallDurationMs) / 1000)
	}

	return ActivityLogEntry{
		Timestamp: time.Now(),
		Model:     modelID,
		Tokens: TokenMetrics{
			CachedTokens:    int(cachedTokens),
			DraftTokens:     draftTokens,
			DraftAccTokens:  draftAccTokens,
			InputTokens:     int(inputTokens),
			OutputTokens:    int(outputTokens),
			PromptPerSecond: promptPerSecond,
			TokensPerSecond: tokensPerSecond,
		},
		DurationMs: durationMs,
	}
}

// hasJSONBody reports whether a response body should be JSON-parsed for
// usage. A missing Content-Type — or one that fails MIME parsing — keeps
// the parse attempt for servers that omit the header; explicitly non-JSON
// types (audio, images, text/plain) are skipped (upstream #1393, #1386).
func hasJSONBody(contentType string) bool {
	if strings.TrimSpace(contentType) == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return true
	}
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// decompressBody decompresses the body based on the Content-Encoding header.
func decompressBody(body []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "gzip":
		reader, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		return io.ReadAll(reader)
	case "deflate":
		// HTTP deflate uses zlib, but some servers omit the wrapper (RFC 9110 §8.4.1.2).
		zr, zerr := zlib.NewReader(bytes.NewReader(body))
		if zerr == nil {
			defer zr.Close()
			var decoded []byte
			decoded, zerr = io.ReadAll(zr)
			if zerr == nil || errors.Is(zerr, zlib.ErrChecksum) {
				return decoded, zerr
			}
		}

		// A raw stream can start with a valid zlib header. In that case,
		// accept the raw decode only if it accounts for the whole body.
		src := bytes.NewReader(body)
		reader := flate.NewReader(src)
		defer reader.Close()
		decoded, err := io.ReadAll(reader)
		if !errors.Is(zerr, zlib.ErrHeader) && (err != nil || src.Len() != 0) {
			return nil, zerr
		}
		return decoded, err
	default:
		return body, nil
	}
}

// filterAcceptEncoding filters Accept-Encoding to only gzip/deflate so response
// bodies remain decompressible for metrics parsing.
func filterAcceptEncoding(acceptEncoding string) string {
	if acceptEncoding == "" {
		return ""
	}

	supported := map[string]bool{"gzip": true, "deflate": true}
	var filtered []string
	for part := range strings.SplitSeq(acceptEncoding, ",") {
		encoding, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if supported[strings.ToLower(encoding)] {
			filtered = append(filtered, strings.TrimSpace(part))
		}
	}
	return strings.Join(filtered, ", ")
}

// responseBodyCopier tees the upstream response to the client while buffering
// it for metrics parsing. Status defaults to 200 until WriteHeader is called.
type responseBodyCopier struct {
	http.ResponseWriter
	body        *bytes.Buffer
	tee         io.Writer
	status      int
	wroteHeader bool
	start       time.Time
}

func newBodyCopier(w http.ResponseWriter) *responseBodyCopier {
	buf := &bytes.Buffer{}
	return &responseBodyCopier{
		ResponseWriter: w,
		body:           buf,
		tee:            io.MultiWriter(w, buf),
		status:         http.StatusOK,
		start:          time.Now(),
	}
}

func (w *responseBodyCopier) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	// On a protocol upgrade (e.g. websocket) the body is raw framed data, not a
	// metrics-parseable response, so write straight to the client without
	// buffering a copy we can't use.
	if w.status == http.StatusSwitchingProtocols {
		return w.ResponseWriter.Write(b)
	}
	return w.tee.Write(b)
}

func (w *responseBodyCopier) WriteHeader(statusCode int) {
	// Forward 1xx interim responses (e.g. 100 Continue) without treating them
	// as the final status (#1316).
	if swaputil.IsInformationalStatus(statusCode) {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = statusCode
	w.ResponseWriter.WriteHeader(statusCode)
}

// MarkStatus records code for metrics without writing to the client, and
// forwards to the wrapped writer so the access-log recorder agrees.
func (w *responseBodyCopier) MarkStatus(code int) {
	w.status = code
	if marker, ok := w.ResponseWriter.(swaputil.StatusMarker); ok {
		marker.MarkStatus(code)
	}
}

// WroteHeader reports whether a response status reached the client.
func (w *responseBodyCopier) WroteHeader() bool { return w.wroteHeader }

// Flush forwards to the underlying writer so streaming responses still flush.
func (w *responseBodyCopier) Flush() {
	f, ok := w.ResponseWriter.(http.Flusher)
	if !ok {
		return
	}
	// Flushing commits the implicit 200, so the response has started even if
	// nothing wrote a header. Recorded here for the same reason as in
	// statusRecorder: the client-closed sentinel must not overwrite it.
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	f.Flush()
}

// Hijack forwards to the underlying writer so httputil.ReverseProxy can take
// over the connection for websocket upgrades.
func (w *responseBodyCopier) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
}

func (w *responseBodyCopier) Status() int          { return w.status }
func (w *responseBodyCopier) StartTime() time.Time { return w.start }
