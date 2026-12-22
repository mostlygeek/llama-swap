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
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/usage"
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
	// toolStatsMaxRows caps the tool_calls table (issue #30); 0 or less
	// disables trimming. Set from config in New.
	toolStatsMaxRows int
	// upstreamOf resolves a model's detected upstream for usage extraction.
	upstreamOf func(modelID string) hint.Upstream
}

func newMetricsMonitor(logger *logmon.Monitor, maxMetrics int, captureBufferMB int, st store.Store, upstreamOf func(modelID string) hint.Upstream) *metricsMonitor {
	if maxMetrics <= 0 {
		maxMetrics = 1000
	}
	mm := &metricsMonitor{
		logger:          logger,
		store:           st,
		maxMetrics:      maxMetrics,
		enableCaptures:  captureBufferMB > 0,
		maxCaptureBytes: int64(captureBufferMB) * 1024 * 1024,
		upstreamOf:      upstreamOf,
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

// newEntry builds the activity entry for a finished request, recording the
// task and what the dispatch layers learned (route, peer, detected upstream).
func (mp *metricsMonitor) newEntry(modelID string, task hint.Task, r *http.Request, recorder *responseBodyCopier) (ActivityLogEntry, hint.Upstream) {
	tm := ActivityLogEntry{
		Timestamp:       time.Now(),
		Model:           modelID,
		Task:            string(task),
		ReqPath:         r.URL.Path,
		RespContentType: recorder.Header().Get("Content-Type"),
		RespStatusCode:  recorder.Status(),
		DurationMs:      int(time.Since(recorder.StartTime()).Milliseconds()),
		Tokens:          TokenMetrics{ReasoningTokens: -1, PromptMs: -1, DecodeMs: -1, QueueMs: -1, CacheRestoreMs: -1},
	}
	tm.Src = activitySource(r)

	upstream := hint.Unknown
	if h := hint.From(r.Context()); h != nil {
		tm.Route = string(h.Route)
		tm.PeerID = h.PeerID
		upstream = h.Upstream
	}
	// A local model's upstream comes from capcompat detection (fork: read at
	// record time instead of process-status plumbing).
	if upstream == hint.Unknown && mp.upstreamOf != nil {
		upstream = mp.upstreamOf(modelID)
	}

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
	return tm, upstream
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
func (mp *metricsMonitor) record(modelID string, task hint.Task, r *http.Request, recorder *responseBodyCopier, cf captureFields, reqBody []byte, reqHeaders map[string]string) {
	tm, upstream := mp.newEntry(modelID, task, r, recorder)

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
		tm.CaptureID = mp.newCaptureID(tm.Timestamp)
		stored, ok := mp.queueMetrics(tm)
		if !ok {
			return
		}
		tm = stored
		// Capture the request only; the failure is surfaced via ErrorMsg
		// rather than storing the (possibly undisplayable) response body.
		tm.HasCapture = mp.storeCapture(tm, r, recorder, cf&^captureRespBody, reqBody, reqHeaders, nil)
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

	// usage.Extract picks the extractor for the upstream this request was
	// served by (hint) and normalizes every format it knows. Non-JSON
	// responses (audio, images) carry no usage and are skipped quietly
	// inside Extract (upstream #1393).
	if u, err := usage.Extract(upstream, r.URL.Path, recorder.Header().Get("Content-Type"), body, recorder.StartTime()); err != nil {
		mp.logger.Warnf("metrics: %v, path=%s, recording minimal metrics", err, r.URL.Path)
	} else if u.Found {
		tm.Tokens = u.Tokens
		tm.DurationMs = u.DurationMs
		// Fork extension (upstream PR #1231, unmerged): embedding and rerank
		// requests generate no output tokens and carry no backend rates, so
		// fall back to the wall-clock duration to supply the prompt rate —
		// Activity then shows a prefill speed instead of "unknown".
		if tm.Tokens.PromptPerSecond < 0 && tm.Tokens.OutputTokens == 0 && tm.Tokens.InputTokens > 0 && tm.DurationMs > 0 {
			uncached := max(tm.Tokens.InputTokens-max(tm.Tokens.CachedTokens, 0), 0)
			if uncached > 0 {
				tm.Tokens.PromptPerSecond = float64(uncached) / (float64(tm.DurationMs) / 1000)
			}
		}
	}

	tm.CaptureID = mp.newCaptureID(tm.Timestamp)
	stored, ok := mp.queueMetrics(tm)
	if !ok {
		return
	}
	tm = stored
	tm.HasCapture = mp.storeCapture(tm, r, recorder, cf, reqBody, reqHeaders, body)
	mp.recordToolCalls(tm, r, reqBody, body, recorder.Header().Get("Content-Type"))
	mp.emitMetric(tm)
}

// recordToolCalls extracts the tool definitions the request offered and the
// tool calls the response emitted (issue #30) and stores them under the
// activity row's ID. Statistics must never fail a request: a read or insert
// failure is logged and otherwise dropped.
func (mp *metricsMonitor) recordToolCalls(tm ActivityLogEntry, r *http.Request, reqBody, respBody []byte, respContentType string) {
	// Only chat-shaped traffic carries tools; skip the parse for everything
	// else (audio, images, embeddings are metered through the same path).
	if respContentType != "" && !strings.Contains(respContentType, "json") &&
		!strings.Contains(respContentType, "text/event-stream") {
		return
	}
	// The middleware buffers the request body only for captures; without
	// captures the restored body from the model lookup is still in memory
	// and safe to re-read (bounded: tool definitions are small).
	if len(reqBody) == 0 {
		reqBody = swaputil.ReadBufferedBody(r, maxToolReqBodyBytes)
	}
	records := extractToolRecords(reqBody, respBody, respContentType)
	if len(records) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mp.store.ToolCalls().Insert(ctx, tm.ID, tm.Timestamp, tm.Model, records, mp.toolStatsMaxRows); err != nil {
		mp.warnf("metrics: failed to store %d tool call records: %v", len(records), err)
	}
}

// newCaptureID returns a capture ID for an activity row recorded at t that
// is about to be stored. Fork note: generated on the caller goroutine so the
// activity row and its capture always share the ID (upstream #1294).
func (mp *metricsMonitor) newCaptureID(t time.Time) string {
	if !mp.enableCaptures {
		return ""
	}
	return store.NewCaptureID(t)
}

// recordRealtime files one row for a finished /v1/realtime websocket.
func (mp *metricsMonitor) recordRealtime(modelID string, task hint.Task, r *http.Request, recorder *responseBodyCopier) {
	tm, _ := mp.newEntry(modelID, task, r, recorder)
	recorder.realtime.fill(&tm)
	stored, ok := mp.queueMetrics(tm)
	if !ok {
		return
	}
	mp.emitMetric(stored)
}

// storeCapture assembles a ReqRespCapture for the entry, honoring the
// captureFields mask, and stores it in the captures database when captures
// are enabled. body is the response body to capture (already decompressed by
// the caller); pass nil to omit it. Sets entry.CaptureID and returns true if
// a capture was stored.
func (mp *metricsMonitor) storeCapture(tm ActivityLogEntry, r *http.Request, recorder *responseBodyCopier, cf captureFields, reqBody []byte, reqHeaders map[string]string, body []byte) bool {
	if !mp.enableCaptures || tm.CaptureID == "" {
		return false
	}
	capture := ReqRespCapture{
		ID:         tm.CaptureID,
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
	return mp.addCapture(context.Background(), capture, tm.Timestamp, canSkipCaptures(r))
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
	// realtime, when set, taps the connection Hijack hands out so a
	// /v1/realtime websocket can be tallied. See realtime.go.
	realtime *realtimeSession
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
		conn, brw, err := hj.Hijack()
		if err != nil {
			return conn, brw, err
		}
		// ReverseProxy hijacks only once the upstream has agreed to switch
		// protocols, and writes that 101 straight to the connection rather
		// than through WriteHeader, so note it here.
		w.status = http.StatusSwitchingProtocols
		w.wroteHeader = true
		if w.realtime != nil {
			conn = &realtimeConn{Conn: conn, session: w.realtime}
		}
		return conn, brw, nil
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not support hijacking")
}

func (w *responseBodyCopier) Status() int          { return w.status }
func (w *responseBodyCopier) StartTime() time.Time { return w.start }
