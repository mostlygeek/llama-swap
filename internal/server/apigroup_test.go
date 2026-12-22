package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func TestServer_InflightMiddleware_AddsAndRemovesEntriesAroundRequestHandling(t *testing.T) {
	tracker := newInflightTracker()
	mw := CreateInflightMiddleware(tracker, config.Config{})

	var duringRequest swaputil.InFlightRequestsEvent
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		duringRequest = tracker.Current()
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	started := time.Now().Add(-time.Second)
	req = req.WithContext(context.WithValue(req.Context(), inflightStartContextKey{}, started))
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-Forwarded-For", "203.0.113.9, 10.0.0.1")
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{
		Model:    "requested-model",
		ModelID:  "resolved-model",
		Metadata: map[string]string{"source": "test"},
	}))

	handler.ServeHTTP(httptest.NewRecorder(), req)

	if len(duringRequest.Requests) != 1 {
		t.Fatalf("inflight requests during request = %d, want 1", len(duringRequest.Requests))
	}
	entry := duringRequest.Requests[0]
	if entry.ID == "" || entry.Model != "resolved-model" || entry.Method != http.MethodPost || entry.ReqPath != "/v1/chat/completions" {
		t.Errorf("inflight entry = %+v", entry)
	}
	if !entry.Timestamp.Equal(started) {
		t.Errorf("timestamp = %v, want request start %v", entry.Timestamp, started)
	}
	if entry.ElapsedMs < 1000 {
		t.Errorf("elapsed ms = %d, want at least 1000", entry.ElapsedMs)
	}
	if entry.Metadata["source"] != "test" {
		t.Errorf("metadata = %v, want source=test", entry.Metadata)
	}
	if entry.RemoteIP != "203.0.113.9" {
		t.Errorf("remote ip = %q, want 203.0.113.9", entry.RemoteIP)
	}
	if entry.ReqHeaders["User-Agent"] != "test-agent" || entry.ReqHeaders["Authorization"] != "[REDACTED]" {
		t.Errorf("request headers = %v", entry.ReqHeaders)
	}
	if got := tracker.Current(); len(got.Requests) != 0 {
		t.Errorf("inflight after request = %+v, want empty", got)
	}
}

func TestServer_InflightMiddleware_IgnoresConfiguredWebsocket(t *testing.T) {
	tracker := newInflightTracker()
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"m1": {Compat: config.CompatConfig{IgnoreWebsockets: true}},
	}}
	var duringRequest swaputil.InFlightRequestsEvent
	handler := CreateInflightMiddleware(tracker, cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		duringRequest = tracker.Current()
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))

	req := httptest.NewRequest(http.MethodGet, "/props?model=m1", nil)
	req.Header.Set("Connection", "keep-alive, Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "m1", ModelID: "m1"}))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if len(duringRequest.Requests) != 0 {
		t.Fatalf("inflight during ignored websocket = %+v, want empty", duringRequest)
	}
}

func TestServer_InflightMiddleware_StreamsResponseUpdates(t *testing.T) {
	events := make(chan swaputil.InFlightRequestsEvent, 8)
	tracker := newInflightTrackerWithPublisher(8, func(update swaputil.InFlightRequestsEvent) {
		events <- update
	})

	release := make(chan struct{})
	done := make(chan struct{})
	handler := CreateInflightMiddleware(tracker, config.Config{})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "secret=value")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
		w.(http.Flusher).Flush()
		<-release
	}))

	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{ModelID: "m1"}))
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()

	_ = waitInflightEvent(t, events, inflightOperationUpsert)
	headers := waitInflightEvent(t, events, inflightOperationUpsert)
	if headers.Request == nil || headers.Request.RespHeaders["Content-Type"] != "text/event-stream" {
		t.Fatalf("response headers event = %+v", headers)
	}
	if headers.Request.RespHeaders["Set-Cookie"] != "[REDACTED]" {
		t.Errorf("response headers = %v", headers.Request.RespHeaders)
	}

	bytesUpdate := waitInflightEvent(t, events, inflightOperationUpsert)
	if bytesUpdate.Request == nil || bytesUpdate.Request.RespBytes != 5 {
		t.Errorf("response bytes event = %+v, want 5", bytesUpdate.Request)
	}

	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return")
	}
	removed := waitInflightEvent(t, events, inflightOperationRemove)
	if removed.ID == "" {
		t.Error("remove event missing id")
	}
}

func TestServer_InflightEventPayloadIncludesRequestEntries(t *testing.T) {
	events := make(chan swaputil.InFlightRequestsEvent, 4)
	tracker := newInflightTrackerWithPublisher(4, func(update swaputil.InFlightRequestsEvent) {
		events <- update
	})

	release := make(chan struct{})
	done := make(chan struct{})
	handler := CreateInflightMiddleware(tracker, config.Config{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))

	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodGet, "/props?model=m1", nil)
		req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{
			Model:   "m1",
			ModelID: "m1",
		}))
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()

	added := waitInflightEvent(t, events, inflightOperationUpsert)
	if added.Request == nil {
		t.Fatal("added request is nil")
	}
	if added.Request.Model != "m1" || added.Request.ReqPath != "/props" {
		t.Errorf("added request = %+v", added.Request)
	}

	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return")
	}
	removed := waitInflightEvent(t, events, inflightOperationRemove)
	if removed.ID != added.Request.ID {
		t.Errorf("removed id = %q, want %q", removed.ID, added.Request.ID)
	}
}

func TestServer_InflightTracker_OutboxDoesNotBlockRequests(t *testing.T) {
	publishStarted := make(chan struct{})
	releasePublisher := make(chan struct{})
	published := make(chan swaputil.InFlightRequestsEvent, 4)
	var blockFirst sync.Once

	tracker := newInflightTrackerWithPublisher(1, func(update swaputil.InFlightRequestsEvent) {
		blockFirst.Do(func() {
			close(publishStarted)
			<-releasePublisher
		})
		published <- update
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	id := tracker.Add(req, func() {})
	select {
	case <-publishStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher did not start")
	}

	// Fill the one-item outbox while the publisher is blocked, then overflow
	// it with the removal. The request path must still return immediately.
	tracker.SetResponseHeaders(id, http.Header{"Content-Type": {"text/event-stream"}})
	removed := make(chan struct{})
	go func() {
		tracker.Remove(id)
		close(removed)
	}()
	select {
	case <-removed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Remove blocked on a busy publisher")
	}

	close(releasePublisher)
	_ = waitInflightEvent(t, published, inflightOperationUpsert)
	recovered := waitInflightEvent(t, published, inflightOperationSnapshot)
	if len(recovered.Requests) != 0 {
		t.Errorf("recovery snapshot = %+v, want no requests", recovered.Requests)
	}
}

func TestServer_InflightCancelByIDCancelsRequestContext(t *testing.T) {
	tracker := newInflightTracker()
	idCh := make(chan string, 1)
	done := make(chan struct{})
	handler := CreateInflightMiddleware(tracker, config.Config{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := tracker.Current()
		if len(current.Requests) != 1 {
			t.Errorf("inflight requests = %d, want 1", len(current.Requests))
			return
		}
		idCh <- current.Requests[0].ID
		<-r.Context().Done()
		close(done)
	}))

	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{ModelID: "m1"}))
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}()

	var id string
	select {
	case id = <-idCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inflight id")
	}
	if !tracker.Cancel(id) {
		t.Fatalf("Cancel(%q) = false, want true", id)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request context was not canceled")
	}
	waitInflightTrackerCount(t, tracker, 0)
}

func waitInflightTrackerCount(t *testing.T, tracker *inflightTracker, total int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if got := tracker.Current(); len(got.Requests) == total {
			return
		}
		select {
		case <-deadline:
			got := tracker.Current()
			t.Fatalf("inflight total = %d, want %d", len(got.Requests), total)
		case <-tick.C:
		}
	}
}

func waitInflightEvent(t *testing.T, events <-chan swaputil.InFlightRequestsEvent, operation string) swaputil.InFlightRequestsEvent {
	t.Helper()
	timer := time.After(2 * time.Second)
	for {
		select {
		case got := <-events:
			if got.Operation == operation {
				return got
			}
		case <-timer:
			t.Fatalf("timed out waiting for inflight operation %q", operation)
		}
	}
}

func TestServer_APIVersion(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.build = BuildInfo{Version: "1.2.3", Commit: "deadbeef", Date: "2026-05-19"}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/version", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["version"] != "1.2.3" || got["commit"] != "deadbeef" || got["build_date"] != "2026-05-19" {
		t.Errorf("body = %v", got)
	}
}

func TestServer_APIHardware(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.hardware = &hw.HardwareSnapshot{
		SchemaVersion: hw.SchemaVersion,
		CapturedAt:    time.Date(2026, time.August, 3, 12, 0, 0, 0, time.UTC),
		Capture: hw.HardwareCapture{
			Scope:    hw.CaptureScopeInferenceHost,
			Method:   hw.CaptureMethodDetected,
			Detector: &hw.DetectorInfo{Name: "llama-swap", Version: "246"},
		},
		Architecture:    hw.Architecture{Name: "x86_64"},
		OperatingSystem: hw.OperatingSystem{Family: "linux"},
		Environment:     hw.ExecutionEnvironment{Kind: "unknown"},
		Memory:          hw.SystemMemory{CapacityBytes: 1024},
		Accelerators:    []hw.Accelerator{},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hardware", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got hw.HardwareSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.SchemaVersion != 1 || got.Memory.CapacityBytes != 1024 || got.Accelerators == nil {
		t.Errorf("body = %+v", got)
	}
}

func TestServer_APIHardwareUnavailable(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/hardware", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}

func TestServer_APIMetricsActivity_Empty(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var page store.ActivityPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if page.Total != 0 || len(page.Data) != 0 {
		t.Errorf("page = %+v, want empty", page)
	}
}

func TestServer_ActivityGraphShortWindows(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	for _, window := range []struct {
		name            string
		length, seconds int64
	}{{"1h", 3600, 300}, {"12h", 43200, 1800}} {
		for _, endpoint := range []string{"overview", "diagnostics"} {
			t.Run(endpoint+"/"+window.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/"+endpoint+"?window="+window.name, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
				}
				var got store.ActivityOverview
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.End-got.Start != window.length || got.BucketSeconds != window.seconds {
					t.Fatalf("window length = %d, bucket seconds = %d", got.End-got.Start, got.BucketSeconds)
				}
			})
		}
	}
}

func TestServer_APIMetricsActivity(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.metrics.enableCaptures = true
	s.metrics.maxCaptureBytes = 1024 * 1024

	entryM1 := ActivityLogEntry{
		Timestamp: time.Unix(1, 0),
		Model:     "m1",
		ReqPath:   "/v1/chat/completions",
		Tokens:    TokenMetrics{InputTokens: 1, OutputTokens: 2},
	}
	captureM1 := ReqRespCapture{
		ID:      store.NewCaptureID(entryM1.Timestamp),
		ReqPath: entryM1.ReqPath,
	}
	entryM1.CaptureID = captureM1.ID
	if ok := s.metrics.addCapture(context.Background(), captureM1, entryM1.Timestamp, false); !ok {
		t.Fatal("addCapture failed")
	}
	storedM1, ok := s.metrics.queueMetrics(entryM1)
	if !ok {
		t.Fatal("queueMetrics m1 failed")
	}
	if _, ok := s.metrics.queueMetrics(ActivityLogEntry{
		Timestamp: time.Unix(2, 0),
		Model:     "m2",
		ReqPath:   "/v1/chat/completions",
		Tokens:    TokenMetrics{InputTokens: 3, OutputTokens: 4},
	}); !ok {
		t.Fatal("queueMetrics m2 failed")
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity?model=m1&limit=10&page=1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
	}
	var page store.ActivityPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if page.Total != 1 || len(page.Data) != 1 {
		t.Fatalf("page = %+v", page)
	}
	if page.Data[0].ID != storedM1.ID || !page.Data[0].HasCapture {
		t.Fatalf("entry = %+v", page.Data[0])
	}
}

func TestServer_APIMetricsActivityFilters(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	// ids 1..4 at ts_created 1000..1003, models m1/m2/m1/m3.
	for i, model := range []string{"m1", "m2", "m1", "m3"} {
		if _, ok := s.metrics.queueMetrics(ActivityLogEntry{
			Timestamp: time.Unix(int64(1000+i), 0),
			Model:     model,
			ReqPath:   "/v1/chat/completions",
		}); !ok {
			t.Fatal("queueMetrics failed")
		}
	}

	// ts_created 1000..1003 as RFC3339. The UI never sends these; they are
	// part of the API for direct consumers.
	at := func(offset int) string {
		return url.QueryEscape(time.Unix(int64(1000+offset), 0).UTC().Format(time.RFC3339))
	}

	tests := []struct {
		name  string
		query string
		want  []int
	}{
		{"repeated model", "?model=m1&model=m3", []int{4, 3, 1}},
		{"single model still works", "?model=m2", []int{2}},
		{"id range", "?min_id=2&max_id=3", []int{3, 2}},
		{"min id only", "?min_id=4", []int{4}},
		{"max id only", "?max_id=2", []int{2, 1}},
		{"id range and model combined", "?model=m1&min_id=2", []int{3}},
		{"start only", "?start=" + at(2), []int{4, 3}},
		{"end only", "?end=" + at(1), []int{2, 1}},
		{"time range inclusive", "?start=" + at(1) + "&end=" + at(2), []int{3, 2}},
		{"time and model combined", "?start=" + at(0) + "&end=" + at(3) + "&model=m1", []int{3, 1}},
		{"time and id range combined", "?start=" + at(0) + "&min_id=3", []int{4, 3}},
		{"no filters", "", []int{4, 3, 2, 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity"+tt.query, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
			}
			var page store.ActivityPage
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if page.Total != len(tt.want) {
				t.Fatalf("Total = %d, want %d", page.Total, len(tt.want))
			}
			if len(page.Data) != len(tt.want) {
				t.Fatalf("len(Data) = %d, want %d", len(page.Data), len(tt.want))
			}
			for i, wantID := range tt.want {
				if page.Data[i].ID != wantID {
					t.Fatalf("Data[%d].ID = %d, want %d", i, page.Data[i].ID, wantID)
				}
			}
		})
	}
}

func TestServer_APIMetricsActivityInvalidFilters(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	for _, query := range []string{
		"?min_id=abc",
		"?max_id=0",
		"?min_id=-1",
		"?min_id=9&max_id=2",
		"?start=nonsense",
		"?end=2026-01-01",
		"?start=2026-02-01T00:00:00Z&end=2026-01-01T00:00:00Z",
	} {
		t.Run(query, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity"+query, nil))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d (body=%q)", w.Code, http.StatusBadRequest, w.Body.String())
			}
		})
	}
}

func TestServer_APIMetricsStats(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	for _, entry := range []ActivityLogEntry{
		{Timestamp: time.Unix(1, 0), Model: "m1", Tokens: TokenMetrics{InputTokens: 1, OutputTokens: 2, CachedTokens: 1, PromptPerSecond: 10, TokensPerSecond: 20}},
		{Timestamp: time.Unix(2, 0), Model: "m1", Tokens: TokenMetrics{InputTokens: 3, OutputTokens: 4, PromptPerSecond: 30, TokensPerSecond: 40}},
		{Timestamp: time.Unix(3, 0), Model: "m2", Tokens: TokenMetrics{InputTokens: 5, OutputTokens: 6, PromptPerSecond: 50}},
	} {
		if _, ok := s.metrics.queueMetrics(entry); !ok {
			t.Fatal("queueMetrics failed")
		}
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/stats?model=m1", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
	}
	var stats store.ActivityStats
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if stats.TotalRequests != 2 || stats.TotalInputTokens != 4 || stats.TotalOutputTokens != 6 || stats.TotalCacheTokens != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.PromptHistogram == nil || stats.GenerationHistogram == nil {
		t.Fatalf("expected histograms: %+v", stats)
	}
	if len(stats.Models) != 1 || stats.Models[0].Model != "m1" {
		t.Fatalf("models = %+v, want only m1", stats.Models)
	}
	if stats.Models[0].Requests != 2 || stats.Models[0].InputTokens != 4 || stats.Models[0].OutputTokens != 6 || stats.Models[0].CachedTokens != 1 {
		t.Fatalf("m1 stats = %+v", stats.Models[0])
	}
	if stats.Models[0].AvgPromptSpeed == nil || *stats.Models[0].AvgPromptSpeed != 20 {
		t.Fatalf("m1 avg prompt speed = %v, want 20", stats.Models[0].AvgPromptSpeed)
	}
	if stats.Models[0].AvgGenSpeed == nil || *stats.Models[0].AvgGenSpeed != 30 {
		t.Fatalf("m1 avg gen speed = %v, want 30", stats.Models[0].AvgGenSpeed)
	}
	if !stats.Models[0].LastUsed.Equal(time.Unix(2, 0).UTC()) {
		t.Fatalf("m1 last used = %v, want %v", stats.Models[0].LastUsed, time.Unix(2, 0).UTC())
	}

	// Without a model filter the endpoint aggregates over every model.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/stats", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if stats.TotalRequests != 3 || len(stats.Models) != 2 {
		t.Fatalf("unfiltered stats = %+v", stats)
	}
	if stats.FirstTimestamp == nil || !stats.FirstTimestamp.Equal(time.Unix(1, 0).UTC()) {
		t.Fatalf("first timestamp = %v", stats.FirstTimestamp)
	}
	if stats.LastTimestamp == nil || !stats.LastTimestamp.Equal(time.Unix(3, 0).UTC()) {
		t.Fatalf("last timestamp = %v", stats.LastTimestamp)
	}
}

func TestServer_APICancelInflight(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	ctx, cancel := context.WithCancel(context.Background())
	id := s.inflight.Add(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx), cancel)
	defer s.inflight.Remove(id)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/inflight/"+id+"/cancel", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 body=%q", w.Code, w.Body.String())
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("cancel endpoint did not cancel request context")
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/inflight/missing/cancel", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", w.Code)
	}
}

func TestServer_InflightMetricsRecordsCompletedOnce(t *testing.T) {
	local := newStubRouter([]string{"m1"}, `{"usage":{"prompt_tokens":1,"completion_tokens":2}}`)
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = configWithModels("m1")

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("m1"))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
	}
	if got := s.inflight.Current(); len(got.Requests) != 0 {
		t.Fatalf("inflight total after request = %d, want 0", len(got.Requests))
	}
	gotMetrics := metricsEntries(t, s.metrics)
	if len(gotMetrics) != 1 {
		t.Fatalf("metrics len = %d, want 1", len(gotMetrics))
	}
	if gotMetrics[0].Model != "m1" || gotMetrics[0].Tokens.InputTokens != 1 || gotMetrics[0].Tokens.OutputTokens != 2 {
		t.Errorf("metric = %+v", gotMetrics[0])
	}
}

func configWithModels(models ...string) config.Config {
	cfg := config.Config{Models: make(map[string]config.ModelConfig, len(models))}
	for _, model := range models {
		cfg.Models[model] = config.ModelConfig{}
	}
	return cfg
}

func TestServer_APIPerformance_Unavailable(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/performance", nil))

	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestServer_APIEvents_InitialPayload(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg.UI.Activity.SessionID = []string{"X-Trace-ID"}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after context cancel")
	}

	body := w.Body.String()
	for _, want := range []string{`"type":"modelStatus"`, `"type":"inflight"`, `"type":"uiConfig"`, `"type":"profileChanged"`, `X-Trace-ID`} {
		if !strings.Contains(body, want) {
			t.Errorf("initial SSE payload missing %s; body=%q", want, body)
		}
	}
	// Log data has its own stream, /api/events/logs.
	if strings.Contains(body, `"type":"logData"`) {
		t.Errorf("/api/events should not carry log data; body=%q", body)
	}
}

// serveLogEvents runs GET target against s for a short time. during is called
// once the handler has subscribed, so it can write live log lines. It returns
// the recorded response after the handler exits.
func serveLogEvents(t *testing.T, s *Server, target string, during func()) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()

	time.Sleep(100 * time.Millisecond)
	if during != nil {
		during()
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after context cancel")
	}
	return w
}

func TestServer_APILogEvents_SelectedStreams(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.logs.ProxyLogs.Info("PROXYHIST")
	s.logs.UpstreamLogs.Info("UPSTREAMHIST")
	s.logs.HttpLogs.Info("HTTPHIST")

	w := serveLogEvents(t, s, "/api/events/logs?stream=proxy&stream=http", func() {
		s.logs.ProxyLogs.Info("PROXYLIVE")
		s.logs.UpstreamLogs.Info("UPSTREAMLIVE")
		s.logs.HttpLogs.Info("HTTPLIVE")
	})

	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	body := w.Body.String()
	for _, want := range []string{`"type":"logData"`, `\"source\":\"proxy\"`, `\"source\":\"http\"`, "PROXYHIST", "HTTPHIST", "PROXYLIVE", "HTTPLIVE"} {
		if !strings.Contains(body, want) {
			t.Errorf("log stream missing %s; body=%q", want, body)
		}
	}
	for _, notWant := range []string{`\"source\":\"upstream\"`, "UPSTREAMHIST", "UPSTREAMLIVE"} {
		if strings.Contains(body, notWant) {
			t.Errorf("log stream should not contain %s; body=%q", notWant, body)
		}
	}
}

func TestServer_APILogEvents_NoHistory(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	// Monitor delivery is asynchronous (Write -> broadcastCh -> publish
	// goroutine), so a write can reach a subscriber registered moments
	// later as a "live" event. Drain the broadcast of the history write
	// through a probe subscriber first, so UPSTREAMHIST can only ever reach
	// the handler as history — which no-history must then skip.
	probe := make(chan struct{}, 1)
	cancelProbe := s.logs.UpstreamLogs.OnLogData(func([]byte) {
		select {
		case probe <- struct{}{}:
		default:
		}
	})
	s.logs.UpstreamLogs.Info("UPSTREAMHIST")
	select {
	case <-probe:
	case <-time.After(2 * time.Second):
		t.Fatal("probe subscriber never received the history write")
	}
	cancelProbe()

	w := serveLogEvents(t, s, "/api/events/logs?stream=upstream&no-history", func() {
		s.logs.UpstreamLogs.Info("UPSTREAMLIVE")
	})

	body := w.Body.String()
	if strings.Contains(body, "UPSTREAMHIST") {
		t.Errorf("history should be skipped; body=%q", body)
	}
	if !strings.Contains(body, "UPSTREAMLIVE") {
		t.Errorf("live data missing; body=%q", body)
	}
}

func TestServer_APILogEvents_InvalidStream(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	for _, target := range []string{"/api/events/logs", "/api/events/logs?stream=proxy&stream=bogus"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", target, w.Code)
		}
	}
}

func TestServer_HandleAPIDeleteCapture(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	// The handler reads the activity row from s.store and the capture from
	// s.metrics' captures database; they must stay the same store, so the
	// default monitor is reused with captures turned on.
	s.metrics.enableCaptures = true
	captureID := s.metrics.newCaptureID(testClock)
	stored, ok := s.metrics.queueMetrics(ActivityLogEntry{
		Timestamp: testClock,
		Model:     "m1",
		ReqPath:   "/v1/chat/completions",
		CaptureID: captureID,
	})
	if !ok {
		t.Fatal("queueMetrics failed")
	}
	if !s.metrics.addCapture(context.Background(), ReqRespCapture{ID: captureID, ReqPath: "/v1/chat/completions"}, testClock, false) {
		t.Fatal("addCapture failed")
	}
	activityID := strconv.Itoa(stored.ID)

	for range 2 {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/captures/"+activityID, nil))
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", w.Code)
		}
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/captures/"+activityID, nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("get after delete: status = %d, want 404", w.Code)
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/captures/abc", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("invalid id: status = %d, want 400", w.Code)
	}

	s.metrics.enableCaptures = false
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/captures/"+activityID, nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("captures disabled: status = %d, want 503", w.Code)
	}
}

func TestServer_APIToolStats(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	// Seed observations across two models and one older window boundary.
	err := s.store.ToolCalls().Insert(context.Background(), 1, time.Unix(1000, 0), "m1", []store.ToolCallRecord{
		{ToolName: "mcp__fs__read_file", Source: "mcp:fs", Target: "/etc/hosts", Outcome: store.ToolCalled, CallIndex: 0},
		{ToolName: "mcp__fs__read_file", Source: "mcp:fs", Target: "/etc/passwd", Outcome: store.ToolCalled, CallIndex: 1},
		{ToolName: "glob", Source: "local", Outcome: store.ToolOffered, CallIndex: -1},
	}, 0)
	if err != nil {
		t.Fatalf("insert m1: %v", err)
	}
	err = s.store.ToolCalls().Insert(context.Background(), 2, time.Unix(2000, 0), "m2", []store.ToolCallRecord{
		{ToolName: "docs__search", Source: "docs", Outcome: store.ToolCalled, CallIndex: 0},
	}, 0)
	if err != nil {
		t.Fatalf("insert m2: %v", err)
	}

	t.Run("totals and ranking", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/tools", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		var got store.ToolCallStats
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.TotalCalls != 3 || got.TotalOffered != 1 {
			t.Fatalf("totals = %d/%d, want 3/1", got.TotalCalls, got.TotalOffered)
		}
		if len(got.ByTool) == 0 || got.ByTool[0].Name != "mcp__fs__read_file" || got.ByTool[0].Calls != 2 {
			t.Fatalf("by_tool[0] = %+v", got.ByTool[0])
		}
		if got.ByTool[0].LastTS != 1000 {
			t.Fatalf("last_ts = %d, want 1000", got.ByTool[0].LastTS)
		}
		if len(got.TopTargets) != 2 || got.TopTargets[0].Target != "/etc/hosts" {
			t.Fatalf("top_targets = %+v", got.TopTargets)
		}
	})

	t.Run("model filter", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/tools?model=m2", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var got store.ToolCallStats
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.TotalCalls != 1 || len(got.ByTool) != 1 || got.ByTool[0].Name != "docs__search" {
			t.Fatalf("filtered stats = %+v", got)
		}
	})

	t.Run("after filter", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/tools?after="+time.Unix(1500, 0).UTC().Format(time.RFC3339), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var got store.ToolCallStats
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.TotalCalls != 1 {
			t.Fatalf("after-filter totals = %d, want 1", got.TotalCalls)
		}
	})

	t.Run("bad params", func(t *testing.T) {
		for _, query := range []string{"?limit=0", "?limit=101", "?after=nope"} {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/tools"+query, nil))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400", query, w.Code)
			}
		}
	})
}
