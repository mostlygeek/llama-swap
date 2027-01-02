package server

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/server/exchange"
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
	source  store.Store
}

func (e ActivityLogEvent) Type() uint32 {
	return swaputil.ActivityLogEventID
}

// metricsMonitor parses upstream responses for token statistics, stores
// activity in a store, and (when captures are enabled) stores
// zstd+CBOR-compressed request/response captures in the store's capture
// repository, bounded to maxCaptureBytes in total.
//
// Captures are written on the request path, but pruning them back under
// maxCaptureBytes runs on a background goroutine so a request never waits for
// old captures to be deleted. The total can briefly exceed maxCaptureBytes
// while a prune is pending.
type metricsMonitor struct {
	store           store.Store
	maxMetrics      int
	logger          *logmon.Monitor
	enableCaptures  bool
	maxCaptureBytes int64

	// Requests may finish after several reloads. Use the current activity
	// limit and capture pruner for every monitor sharing this store.
	retentionOwner *atomic.Pointer[metricsMonitor]

	// pruneCh wakes the prune goroutine. It holds one pending request, so
	// many captures written while a prune runs cause one more prune, not
	// one each. Nil when captures are disabled.
	pruneCh   chan struct{}
	pruneStop context.CancelFunc
	pruneDone chan struct{}
	closeOnce sync.Once
}

// capturePruneTimeout bounds one background prune. A prune after
// captureBuffer is lowered can delete a lot; one that times out is resumed
// by the next capture.
const capturePruneTimeout = 5 * time.Minute

func newMetricsMonitor(logger *logmon.Monitor, maxMetrics int, captureBufferMB int, st store.Store) *metricsMonitor {
	if maxMetrics <= 0 {
		maxMetrics = 1000
	}
	mm := &metricsMonitor{
		logger:         logger,
		store:          st,
		maxMetrics:     maxMetrics,
		enableCaptures: captureBufferMB > 0,
	}
	mm.retentionOwner = new(atomic.Pointer[metricsMonitor])
	mm.retentionOwner.Store(mm)
	if captureBufferMB > 0 {
		mm.maxCaptureBytes = int64(captureBufferMB) * 1024 * 1024
		mm.startCapturePruner()
		// The store outlives a config reload, so apply a lowered
		// captureBuffer now rather than on the next capture.
		mm.requestCapturePrune()
	}
	return mm
}

// TakeOverRetention applies this server's limits to earlier requests.
// Call before serving requests when a reload reuses the store.
func (s *Server) TakeOverRetention(old *Server) {
	// An in-progress prune still holds the previous limit. Stop it
	// before publishing the new owner, even when the limit increases.
	old.metrics.Close()
	s.metrics.retentionOwner = old.metrics.retentionOwner
	s.metrics.retentionOwner.Store(s.metrics)
	// Cover writes between the new monitor's initial prune and the handoff.
	s.metrics.requestCapturePrune()
}

// startCapturePruner starts the goroutine that prunes captures. Close stops
// it.
func (mp *metricsMonitor) startCapturePruner() {
	ctx, cancel := context.WithCancel(context.Background())
	mp.pruneCh = make(chan struct{}, 1)
	mp.pruneStop = cancel
	mp.pruneDone = make(chan struct{})
	go func() {
		defer close(mp.pruneDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-mp.pruneCh:
				mp.pruneCaptures(ctx)
			}
		}
	}()
}

// requestCapturePrune asks the prune goroutine to bring captures back under
// maxCaptureBytes. It never blocks: if a request is already pending, this one
// is folded into it.
func (mp *metricsMonitor) requestCapturePrune() {
	select {
	case mp.retentionOwner.Load().pruneCh <- struct{}{}:
	default:
	}
}

func (mp *metricsMonitor) pruneCaptures(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, capturePruneTimeout)
	defer cancel()
	if err := mp.store.Captures().Prune(ctx, mp.maxCaptureBytes); err != nil && !errors.Is(err, context.Canceled) {
		mp.warnf("failed to prune captures: %v", err)
	}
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
	if mp.store.IsInMemory() {
		if err := mp.store.Activity().Prune(ctx, mp.retentionOwner.Load().maxMetrics); err != nil {
			mp.warnf("failed to prune activity metrics: %v", err)
		}
	}
	return stored, true
}

// updateMetrics replaces a stored row and reports whether that worked.
func (mp *metricsMonitor) updateMetrics(metric ActivityLogEntry) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mp.store.Activity().Update(ctx, metric); err != nil {
		mp.warnf("failed to update activity metric: %v", err)
		return false
	}
	return true
}

// emitMetric publishes an ActivityLogEvent for the given metric.
func (mp *metricsMonitor) emitMetric(metric ActivityLogEntry) {
	event.Emit(ActivityLogEvent{Metrics: metric, source: mp.store})
}

// overlayCaptureState sets HasCapture on entries whose capture is still in
// the capture repository. Stored captures are hidden while captures are
// disabled.
func (mp *metricsMonitor) overlayCaptureState(entries []ActivityLogEntry) {
	var found map[string]bool
	if mp.enableCaptures {
		ids := make([]string, 0, len(entries))
		for i := range entries {
			if entries[i].CaptureID != "" {
				ids = append(ids, entries[i].CaptureID)
			}
		}
		if len(ids) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var err error
			if found, err = mp.store.Captures().Has(ctx, ids); err != nil {
				mp.warnf("failed to look up captures: %v", err)
			}
		}
	}
	for i := range entries {
		entries[i].HasCapture = entries[i].CaptureID != "" && found[entries[i].CaptureID]
	}
}

// newCaptureID returns a capture ID for an activity row recorded at t that
// will get a capture, or "" when captures are disabled. The ID is recorded on
// the row before the capture is written; if writing fails or the capture is
// pruned later, the row simply has no capture.
func (mp *metricsMonitor) newCaptureID(t time.Time) string {
	if !mp.enableCaptures {
		return ""
	}
	return store.NewCaptureID(t)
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

// Close stops the capture prune goroutine, cancelling a prune in progress,
// and waits for it to exit so the store can be closed after it. It is safe to
// call more than once.
func (mp *metricsMonitor) Close() error {
	mp.closeOnce.Do(func() {
		if mp.pruneStop != nil {
			mp.pruneStop()
			<-mp.pruneDone
		}
	})
	return nil
}

// activitySource returns connection metadata for activity records. It
// prefers Tailcat's authenticated source, then falls back to the
// X-Forwarded-For/X-Real-IP headers (prefixed with "xff:" since a proxy
// header is client-supplied and can be spoofed), and finally the raw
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

// newEntry starts the activity row for a finished request: what was asked,
// who asked, where it was routed, and the request's metadata. start is when
// the request began. It also returns the upstream the router detected.
func (mp *metricsMonitor) newEntry(modelID string, task hint.Task, r *http.Request, ex *exchange.Writer, start time.Time) (ActivityLogEntry, hint.Upstream) {
	tm := ActivityLogEntry{
		Timestamp:       time.Now(),
		Model:           modelID,
		Task:            string(task),
		TaskStatus:      string(responseTaskStatus(ex.Status())),
		ReqPath:         r.URL.Path,
		RespContentType: ex.Header().Get("Content-Type"),
		RespStatusCode:  ex.Status(),
		DurationMs:      int(time.Since(start).Milliseconds()),
		Tokens:          TokenMetrics{ReasoningTokens: -1, PromptMs: -1, DecodeMs: -1, QueueMs: -1, CacheRestoreMs: -1},
	}
	if ex.Aborted() && tm.TaskStatus == string(hint.StatusCompleted) {
		// The status was sent before the response was cut off.
		if r.Context().Err() != nil {
			tm.TaskStatus = string(hint.StatusCancelled)
		} else {
			tm.TaskStatus = string(hint.StatusFailed)
			tm.ErrorMsg = "the response ended before it was complete"
		}
	}
	tm.Src = activitySource(r)

	// The router or peer proxy fills the hint while dispatching; it says
	// where the request went and which extractor understands the response.
	upstream := hint.Unknown
	if h := hint.From(r.Context()); h != nil {
		tm.Route = string(h.Route)
		tm.PeerID = h.PeerID
		upstream = h.Upstream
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

// responseTaskStatus is the status of a task that ended with its response.
func responseTaskStatus(code int) hint.TaskStatus {
	switch code {
	case http.StatusOK, http.StatusSwitchingProtocols:
		return hint.StatusCompleted
	case swaputil.StatusClientClosedRequest:
		return hint.StatusCancelled
	}
	return hint.StatusFailed
}

// recordJob files the row of a request that created a background job. The row
// is updated until the job ends. Only the create request is captured.
func (mp *metricsMonitor) recordJob(modelID string, row *jobRow, r *http.Request, resp *responseObserver, cf captureFields, reqBody []byte, reqHeaders map[string]string) {
	tm, _ := mp.newEntry(modelID, row.task, r, resp.ex, resp.start)
	body, err := resp.decodedBody()
	if err != nil {
		mp.warnf("metrics: response decompression failed: %v, path=%s", err, r.URL.Path)
	}
	tm.CaptureID = mp.newCaptureID(tm.Timestamp)
	if stored, ok := row.insert(tm); ok {
		mp.storeCapture(stored, r, resp.ex, cf, reqBody, reqHeaders, body)
	}
}

// recordRealtime files one row for a finished /v1/realtime websocket. Its
// duration is the whole session, and its tokens and metadata are the
// session's tallies. No capture is kept: the traffic is mostly audio.
func (mp *metricsMonitor) recordRealtime(modelID string, task hint.Task, r *http.Request, ex *exchange.Writer, start time.Time, session *realtimeSession) {
	tm, _ := mp.newEntry(modelID, task, r, ex, start)
	session.fill(&tm)
	stored, ok := mp.queueMetrics(tm)
	if !ok {
		return
	}
	mp.emitMetric(stored)
}

// record stores and emits the activity entry for a finished response.
// Successful requests store a zstd+CBOR capture (when enabled) with cf
// controlling which parts are retained. Failed (non-200) requests capture the
// request only and set ErrorMsg to a description of the failure, so the error
// can be inspected without storing unreadable raw response bytes. reqBody and
// reqHeaders are the request data buffered before dispatch. task is the kind
// of inference, from the metered route table.
func (mp *metricsMonitor) record(modelID string, task hint.Task, r *http.Request, resp *responseObserver, cf captureFields, reqBody []byte, reqHeaders map[string]string) {
	ex := resp.ex
	tm, upstream := mp.newEntry(modelID, task, r, ex, resp.start)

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
	if ex.Status() == swaputil.StatusClientClosedRequest {
		mp.debugf("metrics: client disconnected before response, path=%s", r.URL.Path)
		tm.ErrorMsg = "client disconnected before response"
		queueAndEmit()
		return
	}

	if ex.Status() != http.StatusOK {
		mp.logger.Warnf("non-200 response, recording partial metrics: status=%d, path=%s", ex.Status(), r.URL.Path)
		decoded, decErr := resp.decodedBody()
		if decErr != nil {
			mp.logger.Warnf("metrics: response decompression failed: %v, path=%s", decErr, r.URL.Path)
		}
		tm.ErrorMsg = failedErrorMessage(ex.Status(), decoded, decErr)
		tm.CaptureID = mp.newCaptureID(tm.Timestamp)
		stored, ok := mp.queueMetrics(tm)
		if !ok {
			return
		}
		tm = stored
		// Capture the request only; the failure is surfaced via ErrorMsg
		// rather than storing the (possibly undisplayable) response body.
		tm.HasCapture = mp.storeCapture(tm, r, ex, cf&^captureRespBody, reqBody, reqHeaders, nil)
		mp.emitMetric(tm)
		return
	}

	if resp.size == 0 {
		mp.logger.Warn("metrics: empty body, recording minimal metrics")
		queueAndEmit()
		return
	}

	body, err := resp.decodedBody()
	if err != nil {
		mp.logger.Warnf("metrics: decompression failed: %v, path=%s, recording minimal metrics", err, r.URL.Path)
		tm.ErrorMsg = fmt.Sprintf("response decompression failed: %v", err)
		queueAndEmit()
		return
	}

	var u usage.Usage
	if resp.stream != nil {
		u, err = resp.stream.Usage()
	} else {
		u, err = usage.Extract(upstream, r.URL.Path, ex.Header().Get("Content-Type"), body, resp.start)
	}
	if err != nil {
		mp.logger.Warnf("metrics: %v, path=%s, recording minimal metrics", err, r.URL.Path)
	} else if u.Found {
		tm.Tokens = u.Tokens
		tm.DurationMs = u.DurationMs
	}
	if err == nil && resp.stream == nil && usage.FormatOf(ex.Header().Get("Content-Type")) == usage.FormatJSON {
		tm.TaskResults = usage.ReadResults(task, body)
	}

	tm.CaptureID = mp.newCaptureID(tm.Timestamp)
	stored, ok := mp.queueMetrics(tm)
	if !ok {
		return
	}
	tm = stored
	tm.HasCapture = mp.storeCapture(tm, r, ex, cf, reqBody, reqHeaders, body)
	mp.emitMetric(tm)
}

// storeCapture assembles a ReqRespCapture for the stored activity row tm,
// honoring the captureFields mask, and stores it under tm.CaptureID when one
// was assigned. body is the response body to
// capture (already decompressed by the caller); pass nil to omit it. Returns
// true if a capture was stored. A request canSkipCaptures allows is never stored.
func (mp *metricsMonitor) storeCapture(tm ActivityLogEntry, r *http.Request, ex *exchange.Writer, cf captureFields, reqBody []byte, reqHeaders map[string]string, body []byte) bool {
	if !mp.enableCaptures || tm.CaptureID == "" {
		return false
	}
	if canSkipCaptures(r) {
		mp.debugf("metrics: not storing capture, skipCapture granted or no-capture header flag sent, id=%d path=%s", tm.ID, r.URL.Path)
		return false
	}
	capture := ReqRespCapture{
		ID:         tm.ID,
		ReqPath:    r.URL.Path,
		ReqHeaders: reqHeaders,
	}
	if cf&captureReqBody != 0 {
		capture.ReqBody = reqBody
	}
	if cf&captureRespHeaders != 0 {
		capture.RespHeaders = headerMap(ex.Header())
		redactHeaders(capture.RespHeaders)
		delete(capture.RespHeaders, "Content-Encoding")
	}
	if cf&captureRespBody != 0 {
		capture.RespBody = body
	}
	return mp.addCapture(tm.CaptureID, capture)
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
		reader := flate.NewReader(bytes.NewReader(body))
		defer reader.Close()
		return io.ReadAll(reader)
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
