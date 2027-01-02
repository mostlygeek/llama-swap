package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
)

func TestServer_CaptureCompressRoundtrip(t *testing.T) {
	orig := &ReqRespCapture{
		ID:          7,
		ReqPath:     "/v1/chat/completions",
		ReqHeaders:  map[string]string{"Content-Type": "application/json"},
		ReqBody:     []byte(`{"model":"m"}`),
		RespHeaders: map[string]string{"Content-Type": "application/json"},
		RespBody:    []byte(`{"usage":{}}`),
	}

	compressed, uncompressed, err := compressCapture(orig)
	if err != nil {
		t.Fatalf("compressCapture: %v", err)
	}
	if uncompressed == 0 || len(compressed) == 0 {
		t.Fatalf("unexpected sizes: uncompressed=%d compressed=%d", uncompressed, len(compressed))
	}

	got, err := decompressCapture(compressed)
	if err != nil {
		t.Fatalf("decompressCapture: %v", err)
	}
	if got.ID != orig.ID || got.ReqPath != orig.ReqPath ||
		!bytes.Equal(got.ReqBody, orig.ReqBody) || !bytes.Equal(got.RespBody, orig.RespBody) {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
}

func TestServer_CaptureStoreAndRetrieve(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 5)
	if !mm.enableCaptures {
		t.Fatal("captures should be enabled with non-zero buffer")
	}

	capture := ReqRespCapture{ID: 3, ReqPath: "/v1/chat/completions", ReqBody: []byte("hello")}
	if !mm.addCapture("cap-3", capture) {
		t.Fatal("addCapture returned false")
	}

	_, cborBytes, err := compressCapture(&capture)
	if err != nil {
		t.Fatalf("compressCapture: %v", err)
	}
	entry, found, err := mm.store.Captures().Get(context.Background(), "cap-3")
	if err != nil || !found {
		t.Fatalf("Get: found=%v err=%v", found, err)
	}
	if entry.UncompressedBytes != int64(cborBytes) {
		t.Errorf("UncompressedBytes = %d, want CBOR length %d", entry.UncompressedBytes, cborBytes)
	}
	if size := mm.store.Captures().Size(); size.Compressed != int64(len(entry.Data)) || size.Uncompressed != int64(cborBytes) {
		t.Errorf("Size = %+v, want {%d %d}", size, len(entry.Data), cborBytes)
	}

	got := mm.getCaptureByID("cap-3")
	if got == nil || got.ID != 3 || !bytes.Equal(got.ReqBody, []byte("hello")) {
		t.Fatalf("getCaptureByID = %+v", got)
	}
	if mm.getCaptureByID("missing") != nil {
		t.Fatal("expected nil for unknown capture ID")
	}
}

func TestServer_CaptureBufferPrunesOldest(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 1)

	// Random bodies do not compress, so each capture is a bit over 400 KB
	// and only two fit in the 1 MB captureBuffer.
	rng := rand.New(rand.NewSource(1))
	for id := 1; id <= 4; id++ {
		body := make([]byte, 400*1024)
		rng.Read(body)
		if !mm.addCapture(fmt.Sprintf("cap-%d", id), ReqRespCapture{ID: id, ReqBody: body}) {
			t.Fatalf("addCapture %d returned false", id)
		}
	}

	// Pruning runs in the background.
	waitForCaptureSize(t, mm, mm.maxCaptureBytes)
	for id, want := range map[int]bool{1: false, 2: false, 3: true, 4: true} {
		if got := mm.getCaptureByID(fmt.Sprintf("cap-%d", id)) != nil; got != want {
			t.Errorf("capture %d stored = %v, want %v", id, got, want)
		}
	}

	// Rows name their capture by capture ID; a pruned capture or a row
	// without one reads as no capture.
	entries := []ActivityLogEntry{{ID: 2, CaptureID: "cap-2"}, {ID: 3, CaptureID: "cap-3"}, {ID: 5}}
	mm.overlayCaptureState(entries)
	if entries[0].HasCapture || !entries[1].HasCapture || entries[2].HasCapture {
		t.Errorf("HasCapture = [%v %v %v], want [false true false]", entries[0].HasCapture, entries[1].HasCapture, entries[2].HasCapture)
	}
}

// waitForCaptureSize waits for the background pruner to bring the stored
// captures down to at most maxBytes.
func waitForCaptureSize(t *testing.T, mm *metricsMonitor, maxBytes int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for mm.store.Captures().Size().Compressed > maxBytes {
		if time.Now().After(deadline) {
			t.Fatalf("compressed captures size = %d, want <= %d", mm.store.Captures().Size().Compressed, maxBytes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A lowered captureBuffer is applied when the monitor is built, as on a
// config reload that keeps the same store.
func TestServer_CapturePruneOnNewMonitor(t *testing.T) {
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	ctx := context.Background()
	for i := range 3 {
		data := make([]byte, 700*1024)
		if err := st.Captures().Put(ctx, store.CaptureEntry{ID: fmt.Sprintf("cap-%d", i), Data: data}); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}

	mm := newMetricsMonitor(logmon.NewWriter(io.Discard), 100, 1, st)
	t.Cleanup(func() { mm.Close() })
	waitForCaptureSize(t, mm, 1024*1024)

	found, err := st.Captures().Has(ctx, []string{"cap-0", "cap-1", "cap-2"})
	if err != nil {
		t.Fatalf("Has: %v", err)
	}
	if found["cap-0"] || found["cap-1"] || !found["cap-2"] {
		t.Errorf("kept captures = %v, want only cap-2", found)
	}
}

func TestServer_CaptureAfterReload(t *testing.T) {
	log := logmon.NewWriter(io.Discard)
	old := newTestMetricsMonitor(t, log, 100, 8)
	rng := rand.New(rand.NewSource(1))
	capture := func(n int) ReqRespCapture {
		data := make([]byte, n)
		rng.Read(data)
		return ReqRespCapture{ReqBody: data}
	}
	for _, id := range []string{"first", "second"} {
		if !old.addCapture(id, capture(600*1024)) {
			t.Fatalf("failed to store %s", id)
		}
	}
	current := newMetricsMonitor(log, 100, 1, old.store)
	t.Cleanup(func() { current.Close() })
	next := &Server{metrics: current}
	next.TakeOverRetention(&Server{metrics: old})
	old.Close()
	// Wait for the initial prune to finish before the old request writes.
	waitForCaptureSize(t, current, current.maxCaptureBytes)
	if !old.addCapture("late", capture(600*1024)) {
		t.Fatal("late capture was dropped")
	}
	waitForCaptureSize(t, current, current.maxCaptureBytes)
	if current.getCaptureByID("second") != nil || current.getCaptureByID("late") == nil {
		t.Fatal("expected only the latest capture")
	}
	if old.addCapture("oversize", capture(1200*1024)) {
		t.Fatal("late capture exceeded the new buffer")
	}
	if current.getCaptureByID("late") == nil {
		t.Fatal("oversized capture displaced the latest retained one")
	}
}

func TestServer_CaptureDisabledAfterReload(t *testing.T) {
	log := logmon.NewWriter(io.Discard)
	old := newTestMetricsMonitor(t, log, 100, 8)
	mid := newMetricsMonitor(log, 100, 1, old.store)
	defer mid.Close()
	off := newMetricsMonitor(log, 100, 0, old.store)
	defer off.Close()
	a, b, c := &Server{metrics: old}, &Server{metrics: mid}, &Server{metrics: off}
	b.TakeOverRetention(a)
	c.TakeOverRetention(b)
	if old.addCapture("late", ReqRespCapture{ID: 1}) {
		t.Fatal("late request stored a capture after two reloads disabled captures")
	}
}

func TestServer_CapturePrunerHandoff(t *testing.T) {
	log := logmon.NewWriter(io.Discard)
	defer log.Close()
	old := newTestMetricsMonitor(t, log, 100, 1)
	next := newMetricsMonitor(log, 100, 8, old.store)
	defer next.Close()
	old.requestCapturePrune()
	current := &Server{metrics: next}
	current.TakeOverRetention(&Server{metrics: old})
	select {
	case <-old.pruneDone:
	default:
		t.Fatal("old pruner still applying the smaller limit after handoff")
	}
	select {
	case <-next.pruneDone:
		t.Fatal("stopped the current pruner")
	default:
	}
}

func TestServer_CapturePrunerClose(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 1)
	if err := mm.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-mm.pruneDone:
	default:
		t.Fatal("prune goroutine still running after Close")
	}
	if err := mm.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Requests finishing after Close must not block on the pruner.
	for range 3 {
		mm.requestCapturePrune()
	}

	disabled := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 0)
	disabled.requestCapturePrune()
	if err := disabled.Close(); err != nil {
		t.Fatalf("Close with captures disabled: %v", err)
	}
}

func TestServer_CaptureIDCollisionKeepsFirst(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 5)
	if !mm.addCapture("26103120-abcd", ReqRespCapture{ID: 1, ReqPath: "/first"}) {
		t.Fatal("first addCapture returned false")
	}
	if mm.addCapture("26103120-abcd", ReqRespCapture{ID: 2, ReqPath: "/second"}) {
		t.Fatal("addCapture with a taken ID should return false")
	}
	if got := mm.getCaptureByID("26103120-abcd"); got == nil || got.ID != 1 {
		t.Fatalf("getCaptureByID = %+v, want the first capture", got)
	}
}

func TestServer_CaptureTooLargeSkipped(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 1)
	body := make([]byte, 2*1024*1024)
	rand.New(rand.NewSource(1)).Read(body)
	if mm.addCapture("cap-1", ReqRespCapture{ID: 1, ReqBody: body}) {
		t.Fatal("addCapture should reject a capture larger than captureBuffer")
	}
	if mm.store.Captures().Size() != (store.CaptureSize{}) {
		t.Fatal("rejected capture should not be stored")
	}
}

func TestServer_CaptureDisabled(t *testing.T) {
	mm := newTestMetricsMonitor(t, logmon.NewWriter(io.Discard), 100, 0)
	if mm.enableCaptures {
		t.Fatal("captures should be disabled with zero buffer")
	}
	if mm.newCaptureID(time.Now()) != "" {
		t.Fatal("newCaptureID should return \"\" when disabled")
	}
	if mm.addCapture("cap-1", ReqRespCapture{ID: 1}) {
		t.Fatal("addCapture should return false when disabled")
	}
	if mm.getCaptureByID("cap-1") != nil {
		t.Fatal("getCaptureByID should return nil when disabled")
	}
}

func TestServer_CaptureFieldsFor(t *testing.T) {
	if got := captureFieldsFor("/v1/chat/completions"); got != captureAll {
		t.Fatalf("default = %b, want captureAll", got)
	}
	if got := captureFieldsFor("/v1/audio/speech"); got != captureReqAll|captureRespHeaders {
		t.Fatalf("/v1/audio/speech = %b", got)
	}
}

// jsonBody builds an embeddings-style JSON body of roughly n bytes.
func jsonBody(n int, seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, 0, n+32)
	b = append(b, `{"data":[{"index":0,"embedding":[`...)
	for len(b) < n {
		b = append(b, fmt.Sprintf("%.7f,", r.Float64()*2-1)...)
	}
	return append(b, `0]}]}`...)
}

// A body larger than the encoder window (1 MiB) and block size takes the
// multi-block path with history shifting; it must still round-trip intact.
func TestServer_CaptureCompressLargeBody(t *testing.T) {
	orig := &ReqRespCapture{
		ID:       11,
		ReqPath:  "/v1/embeddings",
		ReqBody:  jsonBody(512<<10, 1),
		RespBody: jsonBody(3<<20, 2),
	}

	compressed, uncompressed, err := compressCapture(orig)
	if err != nil {
		t.Fatalf("compressCapture: %v", err)
	}
	if len(compressed) >= uncompressed {
		t.Fatalf("expected compression: compressed=%d uncompressed=%d", len(compressed), uncompressed)
	}

	got, err := decompressCapture(compressed)
	if err != nil {
		t.Fatalf("decompressCapture: %v", err)
	}
	if got.ID != orig.ID || !bytes.Equal(got.ReqBody, orig.ReqBody) || !bytes.Equal(got.RespBody, orig.RespBody) {
		t.Fatal("large body roundtrip mismatch")
	}
}

// More goroutines than zstdConcurrency share the single encoder/decoder;
// every goroutine must get back exactly what it compressed.
func TestServer_CaptureCompressConcurrent(t *testing.T) {
	const workers = 16
	const rounds = 8

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				orig := &ReqRespCapture{
					ID:       w*rounds + i,
					ReqPath:  "/v1/chat/completions",
					RespBody: jsonBody(64<<10, int64(w*rounds+i)),
				}
				compressed, _, err := compressCapture(orig)
				if err != nil {
					errs <- err
					return
				}
				got, err := decompressCapture(compressed)
				if err != nil {
					errs <- err
					return
				}
				if got.ID != orig.ID || !bytes.Equal(got.RespBody, orig.RespBody) {
					errs <- fmt.Errorf("worker %d round %d: roundtrip mismatch", w, i)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// BenchmarkCaptureCompress reports the transient allocations of compressing a
// 2 MiB embeddings-style capture through the shared encoder.
func BenchmarkCaptureCompress(b *testing.B) {
	capture := &ReqRespCapture{
		ID:       1,
		ReqPath:  "/v1/embeddings",
		ReqBody:  jsonBody(4<<10, 1),
		RespBody: jsonBody(2<<20, 2),
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := compressCapture(capture); err != nil {
			b.Fatal(err)
		}
	}
}

// heapInuse returns the live heap after a full GC.
func heapInuse() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapInuse
}

// BenchmarkCaptureEncoderRetained measures the heap one encoder retains once
// every sub-encoder has been used, which is what an encoder converges to on a
// busy server. "before" is the library defaults the capture sync.Pool used
// before #1106 (GOMAXPROCS sub-encoders, 8 MiB window); multiply its
// retained-MiB by the peak number of concurrent requests to get the old pool
// footprint. "after" is zstdEncOptions; since one encoder is shared, its
// retained-MiB is the total cap for capture compression.
//
// Measured on a 4-core host with a 2 MiB embeddings-style body:
//
//	before  82.7 retained-MiB per pooled encoder (20.7 MiB per core)
//	after   26.7 retained-MiB total
func BenchmarkCaptureEncoderRetained(b *testing.B) {
	cases := []struct {
		name string
		opts []zstd.EOption
	}{
		{"before", []zstd.EOption{zstd.WithEncoderLevel(zstd.SpeedBetterCompression)}},
		{"after", zstdEncOptions},
	}
	src := jsonBody(2<<20, 3)
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			base := heapInuse()
			enc, err := zstd.NewWriter(nil, tc.opts...)
			if err != nil {
				b.Fatal(err)
			}
			// Touch every sub-encoder so each allocates its history buffer.
			for i := 0; i < runtime.GOMAXPROCS(0)+1; i++ {
				enc.EncodeAll(src, nil)
			}
			retained := float64(heapInuse()-base) / (1 << 20)
			runtime.KeepAlive(enc)

			b.ReportAllocs()
			for b.Loop() {
				enc.EncodeAll(src, nil)
			}
			b.ReportMetric(retained, "retained-MiB")
		})
	}
}
