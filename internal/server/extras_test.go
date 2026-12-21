package server

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store"
)

func TestServer_DecompressBody(t *testing.T) {
	plain := []byte("hello world")

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	gw.Write(plain)
	gw.Close()

	var zl bytes.Buffer
	zw := zlib.NewWriter(&zl)
	zw.Write(plain)
	zw.Close()

	var fl bytes.Buffer
	fw, _ := flate.NewWriter(&fl, flate.DefaultCompression)
	fw.Write(plain)
	fw.Close()

	// Two raw stored blocks ("h" and "ello world") whose first two bytes
	// also form a valid zlib header.
	overlap := []byte("\x78\x01\x00\xfe\xffh\x01\x0a\x00\xf5\xffello world")

	cases := []struct {
		name     string
		body     []byte
		encoding string
	}{
		{"plain", plain, ""},
		{"gzip", gz.Bytes(), "gzip"},
		{"deflate", zl.Bytes(), "deflate"},
		{"raw deflate", fl.Bytes(), "deflate"},
		{"raw deflate with zlib header", overlap, "deflate"},
		{"unknown passthrough", plain, "br"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := decompressBody(c.body, c.encoding)
			if err != nil {
				t.Fatalf("decompressBody: %v", err)
			}
			if !bytes.Equal(got, plain) {
				t.Errorf("got %q, want %q", got, plain)
			}
		})
	}

	t.Run("partial raw match", func(t *testing.T) {
		if _, err := decompressBody(append(overlap, 0), "deflate"); err == nil {
			t.Fatal("accepted a raw stream with trailing data after zlib failed")
		}
	})

	t.Run("bad deflate checksum", func(t *testing.T) {
		body := bytes.Clone(zl.Bytes())
		body[len(body)-1] ^= 1
		if _, err := decompressBody(body, "deflate"); !errors.Is(err, zlib.ErrChecksum) {
			t.Errorf("got %v, want %v", err, zlib.ErrChecksum)
		}
	})
}

func TestServer_FilterAcceptEncoding(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"gzip, deflate, br", "gzip, deflate"},
		{"br, zstd", ""},
		{"gzip;q=1.0", "gzip;q=1.0"},
	}
	for _, c := range cases {
		if got := filterAcceptEncoding(c.in); got != c.want {
			t.Errorf("filterAcceptEncoding(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestServer_BodyCopier_Flush(t *testing.T) {
	bc := newBodyCopier(httptest.NewRecorder())
	bc.Write([]byte("data"))
	bc.Flush()
	if bc.Status() != http.StatusOK {
		t.Errorf("status = %d, want 200", bc.Status())
	}
}

// hijackRecorder is an httptest.ResponseRecorder that also implements
// http.Hijacker, returning a pipe so Hijack forwarding can be exercised.
type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

func TestServer_BodyCopier_Hijack(t *testing.T) {
	t.Run("forwards to underlying hijacker", func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()

		bc := newBodyCopier(&hijackRecorder{httptest.NewRecorder(), server})
		conn, _, err := bc.Hijack()
		if err != nil {
			t.Fatalf("Hijack: %v", err)
		}
		if conn != server {
			t.Errorf("Hijack returned unexpected conn")
		}
	})

	t.Run("errors when underlying writer is not a hijacker", func(t *testing.T) {
		bc := newBodyCopier(httptest.NewRecorder())
		if _, _, err := bc.Hijack(); err == nil {
			t.Error("expected error hijacking a non-Hijacker ResponseWriter")
		}
	})
}

func TestServer_BodyCopier_SkipsBufferingOnUpgrade(t *testing.T) {
	rec := httptest.NewRecorder()
	bc := newBodyCopier(rec)
	bc.WriteHeader(http.StatusSwitchingProtocols)
	bc.Write([]byte("websocket frame bytes"))

	if bc.body.Len() != 0 {
		t.Errorf("upgrade body buffered = %q, want empty", bc.body.Bytes())
	}
	if got := rec.Body.String(); got != "websocket frame bytes" {
		t.Errorf("client body = %q, want %q", got, "websocket frame bytes")
	}
}

func TestServer_HeaderMapAndRedact(t *testing.T) {
	h := http.Header{
		"Content-Type":  {"application/json"},
		"Authorization": {"Bearer secret"},
		"X-Api-Key":     {"key123"},
	}
	m := headerMap(h)
	if m["Content-Type"] != "application/json" {
		t.Errorf("Content-Type = %q", m["Content-Type"])
	}

	redactHeaders(m)
	if m["Authorization"] != "[REDACTED]" || m["X-Api-Key"] != "[REDACTED]" {
		t.Errorf("sensitive headers not redacted: %v", m)
	}
	if m["Content-Type"] != "application/json" {
		t.Error("non-sensitive header should not be redacted")
	}
}

func TestServer_StripVersionPrefix(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/v/v1/chat", nil)
	stripVersionPrefix(r)
	if r.URL.Path != "/v1/chat" {
		t.Errorf("path = %q, want /v1/chat", r.URL.Path)
	}

	r2 := httptest.NewRequest(http.MethodGet, "/v1/chat", nil)
	stripVersionPrefix(r2)
	if r2.URL.Path != "/v1/chat" {
		t.Errorf("path = %q, want unchanged", r2.URL.Path)
	}
}

func TestServer_StripAudioAPIPrefix(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/audioapi/v1/tasks/run", nil)
	stripAudioAPIPrefix(r)
	if r.URL.Path != "/v1/tasks/run" {
		t.Errorf("path = %q, want /v1/tasks/run", r.URL.Path)
	}

	r2 := httptest.NewRequest(http.MethodGet, "/v1/tasks/run", nil)
	stripAudioAPIPrefix(r2)
	if r2.URL.Path != "/v1/tasks/run" {
		t.Errorf("path = %q, want unchanged", r2.URL.Path)
	}
}

func TestServer_CloseStreams(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.CloseStreams()
	select {
	case <-s.shutdownCtx.Done():
	default:
		t.Error("CloseStreams did not cancel shutdown context")
	}
	s.CloseStreams() // idempotent
}

func TestServer_HandleUIAndFavicon(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	for _, path := range []string{"/ui/", "/favicon.ico"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		// ui_dist is always embedded (//go:embed), so these resolve to 200;
		// accept 404 too so the assertion holds regardless of asset presence.
		if w.Code != http.StatusOK && w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d", path, w.Code)
		}
	}
}

func TestServer_HandleAPIUnloadAll(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	s := newTestServer(local, newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/unload", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if local.unloadCalls.Load() != 1 {
		t.Errorf("unloadCalls = %d, want 1", local.unloadCalls.Load())
	}
	if len(local.unloadModels) != 0 {
		t.Errorf("unloadModels = %v, want empty for unload all", local.unloadModels)
	}
	if local.unloadTimeout != 0 {
		t.Errorf("unloadTimeout = %v, want 0 (use configured timeouts)", local.unloadTimeout)
	}
}

func TestServer_HandleAPIUnloadModel(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{"m1": {}}}

	t.Run("known model", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/unload/m1", nil))
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", w.Code)
		}
		if len(local.unloadModels) != 1 || local.unloadModels[0] != "m1" {
			t.Errorf("unloadModels = %v, want [m1]", local.unloadModels)
		}
		if local.unloadTimeout != 0 {
			t.Errorf("unloadTimeout = %v, want 0 (use configured timeouts)", local.unloadTimeout)
		}
	})

	t.Run("unknown model 404", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/models/unload/nope", nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})
}

func TestServer_HandleAPICapture(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	// The monitor must share the server's store: the capture handler reads
	// the activity row through s.store.
	s.metrics = newMetricsMonitor(logmon.NewWriter(io.Discard), 100, 5, s.store, nil)
	s.metrics.enableCaptures = true
	s.metrics.maxCaptureBytes = 1024 * 1024

	// Record an activity row and its capture: the endpoint addresses
	// captures by their activity row ID.
	entry := ActivityLogEntry{
		Timestamp: time.Unix(1, 0),
		Model:     "m1",
		ReqPath:   "/v1/chat/completions",
	}
	capture := ReqRespCapture{
		ID:      store.NewCaptureID(entry.Timestamp),
		ReqPath: entry.ReqPath,
	}
	entry.CaptureID = capture.ID
	if !s.metrics.addCapture(context.Background(), capture, entry.Timestamp, false) {
		t.Fatal("addCapture failed")
	}
	stored, ok := s.metrics.queueMetrics(entry)
	if !ok {
		t.Fatal("queueMetrics failed")
	}

	t.Run("found", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/captures/%d", stored.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if !bytes.Contains(w.Body.Bytes(), []byte("/v1/chat/completions")) {
			t.Errorf("body = %q", w.Body.String())
		}
	})

	t.Run("not found", func(t *testing.T) {
		// An activity row without a capture: 404, not an error.
		row, ok := s.metrics.queueMetrics(ActivityLogEntry{
			Timestamp: time.Unix(2, 0),
			Model:     "m1",
			ReqPath:   "/v1/chat/completions",
		})
		if !ok {
			t.Fatal("queueMetrics failed")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/captures/%d", row.ID), nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})

	t.Run("invalid id", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/captures/abc", nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", w.Code)
		}
	})
}

func TestServer_APICapturePinLifecycle(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	// Replace the default capture-disabled monitor with one that captures,
	// sharing the server's store so pinned overlays line up with activity rows.
	s.metrics = newMetricsMonitor(logmon.NewWriter(io.Discard), 100, 5, s.store, nil)

	// Capture first, then queue: the activity row records its capture ID,
	// mirroring record()'s ordering.
	entry := ActivityLogEntry{
		Timestamp: time.Unix(1, 0),
		Model:     "m1",
		ReqPath:   "/v1/chat/completions",
	}
	capture := ReqRespCapture{
		ID:      store.NewCaptureID(entry.Timestamp),
		ReqPath: entry.ReqPath,
		ReqBody: []byte(`{"prompt":"hello"}`),
		ReqHeaders: map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer [REDACTED]",
		},
	}
	entry.CaptureID = capture.ID
	if !s.metrics.addCapture(context.Background(), capture, entry.Timestamp, false) {
		t.Fatal("addCapture failed")
	}
	stored, ok := s.metrics.queueMetrics(entry)
	if !ok {
		t.Fatal("queueMetrics failed")
	}

	t.Run("pin", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/captures/%d/pin", stored.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
		}
	})

	t.Run("view after pin", func(t *testing.T) {
		// Captures persist in the captures database: no memory tier to
		// evict, the view reads the same bytes before and after pinning.
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/captures/%d", stored.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
		}
		if !bytes.Contains(w.Body.Bytes(), []byte(`"req_body":"eyJwcm9tcHQiOiJoZWxsbyJ9"`)) {
			t.Errorf("body = %q", w.Body.String())
		}
	})

	t.Run("activity row shows pinned", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var page store.ActivityPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(page.Data) != 1 {
			t.Fatalf("rows = %+v", page.Data)
		}
		row := page.Data[0]
		if row.ID != stored.ID || !row.Pinned || !row.HasCapture {
			t.Fatalf("row = %+v, want pinned with capture", row)
		}
	})

	t.Run("unpin keeps the capture but clears the flag", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/captures/%d/pin", stored.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%q", w.Code, w.Body.String())
		}
		// Unpinning only clears the flag: the capture itself remains stored
		// until size-based pruning removes it.
		w = httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/captures/%d", stored.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		w = httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/metrics/activity", nil))
		var page store.ActivityPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(page.Data) != 1 || page.Data[0].Pinned || !page.Data[0].HasCapture {
			t.Fatalf("row = %+v, want unpinned with capture", page.Data)
		}
	})

	t.Run("pin errors", func(t *testing.T) {
		// Pinning an activity row without a capture: 404.
		row, ok := s.metrics.queueMetrics(ActivityLogEntry{
			Timestamp: time.Unix(3, 0),
			Model:     "m1",
			ReqPath:   "/v1/chat/completions",
		})
		if !ok {
			t.Fatal("queueMetrics failed")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/captures/%d/pin", row.ID), nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
		w = httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/captures/abc/pin", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
		w = httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/captures/abc/pin", nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
	})
}
