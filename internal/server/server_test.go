package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/docagent"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// stubRouter is a minimal router.LocalRouter for Server dispatch tests.
type stubRouter struct {
	models        map[string]bool
	response      string
	serveHTTP     func(http.ResponseWriter, *http.Request)
	shutdownCalls atomic.Int32
	running       map[string]process.ProcessState
	readySince    map[string]time.Time
	loading       map[string]*process.LoadingProgress
	unloadCalls   atomic.Int32
	unloadModels  []string
	unloadTimeout time.Duration
	loggers       map[string]*logmon.Monitor
	onUnload      func()
}

func newStubRouter(models []string, response string) *stubRouter {
	m := make(map[string]bool, len(models))
	for _, id := range models {
		m[id] = true
	}
	return &stubRouter{models: m, response: response}
}

func (s *stubRouter) Handles(model string) bool      { return s.models[model] }
func (s *stubRouter) Shutdown(_ time.Duration) error { s.shutdownCalls.Add(1); return nil }
func (s *stubRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.serveHTTP != nil {
		s.serveHTTP(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(s.response)) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
}

func (s *stubRouter) RunningModels() map[string]process.ProcessState { return s.running }
func (s *stubRouter) RunningStatus() map[string]process.Status {
	out := make(map[string]process.Status, len(s.running))
	for id, st := range s.running {
		out[id] = process.Status{State: st, ReadySince: s.readySince[id], Loading: s.loading[id]}
	}
	return out
}
func (s *stubRouter) Unload(timeout time.Duration, models ...string) {
	s.unloadCalls.Add(1)
	s.unloadTimeout = timeout
	s.unloadModels = append([]string(nil), models...)
	if s.onUnload != nil {
		s.onUnload()
	}
}

func (s *stubRouter) SetStartGate(gate func(modelID string) error) {}

func (s *stubRouter) CatalogStatus() []router.PeerCatalogStatus { return nil }

func (s *stubRouter) RefreshCatalog(ctx context.Context, peerID string) (bool, error) {
	return false, router.ErrPeerNotFound
}

func (s *stubRouter) Evictions(ctx context.Context, targets ...string) (map[string]scheduler.Eviction, error) {
	return map[string]scheduler.Eviction{}, nil
}

func (s *stubRouter) ProcessLogger(modelID string) (*logmon.Monitor, bool) {
	if s.loggers != nil {
		if lg, ok := s.loggers[modelID]; ok {
			return lg, true
		}
	}
	return nil, false
}

// newTestServer wires a Server with stub routers and a built mux.
func newTestServer(local router.LocalRouter, peer router.Router) *Server {
	return newTestServerWithConfig(config.Config{}, local, peer)
}

// newTestServerWithConfig is newTestServer with a caller-supplied config, for
// tests that exercise config-driven middleware wiring in routes().
func newTestServerWithConfig(cfg config.Config, local router.LocalRouter, peer router.Router) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	logs := logmon.NewGroup(io.Discard, true, true, true)
	proxylog := logs.ProxyLogs
	st, err := sqlite.New("", "")
	if err != nil {
		panic(err)
	}
	// mustAuthHooks builds cfg's auth chain the way New does, for tests that
	// assemble a Server by hand. An empty config yields the allow hook, so
	// unauthenticated test requests pass.
	hooks, err := auth.NewHooks(cfg.EffectiveAuth(), nil)
	if err != nil {
		panic(err)
	}
	peerRouter := &peerStub{Router: peer}
	s := &Server{
		cfg:         cfg,
		authHooks:   hooks,
		uiSessions:  newUISessions(cfg.UI.Session),
		logs:        logs,
		inflight:    newInflightTracker(),
		metrics:     newMetricsMonitor(proxylog, 0, 0, st, nil),
		store:       st,
		locks:       lock.New(st.KeyValue()),
		capcompat:   capcompat.New(st.Cache(), proxylog),
		local:       local,
		peer:        peerRouter,
		shutdownCtx: ctx,
		shutdownFn:  cancel,
	}
	s.routes()
	return s
}

// peerStub adapts a plain Router into the PeerRouter interface for tests.
type peerStub struct {
	router.Router
}

func (p *peerStub) CatalogStatus() []router.PeerCatalogStatus { return nil }

func (p *peerStub) RefreshCatalog(ctx context.Context, peerID string) (bool, error) {
	return false, router.ErrPeerNotFound
}

// newTestServerWithReference is newTestServer plus an indexed documentation
// library, for the /api/mcp tests. Handlers read s.reference at request time,
// so no re-registration is needed.
func newTestServerWithReference(local router.LocalRouter, peer router.Router, fsys fs.FS) *Server {
	s := newTestServer(local, peer)
	s.reference = docagent.New(fsys)

	registry, err := mcptools.New(
		docagent.NewDocsProvider(s.reference),
		mcptools.NewSysProvider(func() time.Time { return testClock }),
		config.NewConfigProvider(s.cfg),
	)
	if err != nil {
		panic(err)
	}
	s.tools = registry
	return s
}

// testClock is the fixed instant SysProvider reports in tests.
var testClock = time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)

func newTestMetricsMonitor(t *testing.T, logger *logmon.Monitor, maxMetrics int, captureBufferMB int) *metricsMonitor {
	t.Helper()
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return newMetricsMonitor(logger, maxMetrics, captureBufferMB, st, nil)
}

func metricsEntries(t *testing.T, mm *metricsMonitor) []ActivityLogEntry {
	t.Helper()
	page, err := mm.store.Activity().List(context.Background(), store.ActivityQuery{Limit: 1000, Page: 1})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	mm.overlayCaptureState(context.Background(), page.Data)
	return page.Data
}

func chatRequest(model string) *http.Request {
	body := strings.NewReader(`{"model":"` + model + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// multipartRequest builds a multipart POST carrying the given model field,
// like the /v1/videos create endpoints accept (upstream PR #991).
func multipartRequest(path, model string) *http.Request {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", model); err != nil {
		panic(err)
	}
	if err := mw.Close(); err != nil {
		panic(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// audioTaskRequest builds a JSON POST to the /audioapi/v1/tasks/run endpoint
// carrying the given model field.
func audioTaskRequest(model string) *http.Request {
	body := strings.NewReader(`{"model":"` + model + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/audioapi/v1/tasks/run", body)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func TestServer_New_GroupConfig(t *testing.T) {
	discard := logmon.NewGroup(io.Discard, true, true, true)
	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Routing.Router.Use = "group"
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil)
	if err != nil {
		t.Fatalf("New (group): %v", err)
	}
	if _, ok := s.local.(*router.Group); !ok {
		t.Fatalf("localRouter=%T want *router.Group", s.local)
	}
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestServer_New_MatrixConfig(t *testing.T) {
	discard := logmon.NewGroup(io.Discard, true, true, true)
	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Models = map[string]config.ModelConfig{
		"model": {
			Cmd:   "echo ready",
			Proxy: "http://localhost:8080",
		},
	}
	cfg.Routing.Router.Use = "matrix"
	cfg.Routing.Router.Settings.Matrix = &config.MatrixConfig{
		Sets: config.OrderedSets{{Name: "single", DSL: "model"}},
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil)
	if err != nil {
		t.Fatalf("New (matrix): %v", err)
	}
	if _, ok := s.local.(*router.Matrix); !ok {
		t.Fatalf("localRouter=%T want *router.Matrix", s.local)
	}
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestServer_RouteToLocalModel(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-model"}, "local response"),
		newStubRouter(nil, ""),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("local-model"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if w.Body.String() != "local response" {
		t.Errorf("body=%q want %q", w.Body.String(), "local response")
	}
}

func TestServer_RouteToPeerModel(t *testing.T) {
	s := newTestServer(
		newStubRouter(nil, ""),
		newStubRouter([]string{"peer-model"}, "peer response"),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("peer-model"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if w.Body.String() != "peer response" {
		t.Errorf("body=%q want %q", w.Body.String(), "peer response")
	}
}

func TestServer_RouteToLocalModel_PrefersLocalCollision(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"shared"}, "local response"),
		newStubRouter([]string{"shared"}, "peer response"),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("shared"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if w.Body.String() != "local response" {
		t.Errorf("body=%q want local response", w.Body.String())
	}
}

func TestServer_GlobalConcurrencyLimit(t *testing.T) {
	t.Run("zero disables the limiter, unbounded requests pass", func(t *testing.T) {
		s := newTestServerWithConfig(
			config.Config{GlobalConcurrencyLimit: 0},
			newStubRouter([]string{"local-model"}, "ok"),
			newStubRouter(nil, ""),
		)

		for i := 0; i < 5; i++ {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, chatRequest("local-model"))
			if w.Code != http.StatusOK {
				t.Fatalf("request %d: status=%d body=%q", i, w.Code, w.Body.String())
			}
		}
	})

	t.Run("rejects requests beyond the configured limit with 429", func(t *testing.T) {
		release := make(chan struct{})
		started := make(chan struct{})
		blocking := newStubRouter([]string{"local-model"}, "")
		blocking.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		}

		s := newTestServerWithConfig(
			config.Config{GlobalConcurrencyLimit: 1},
			blocking,
			newStubRouter(nil, ""),
		)

		done := make(chan struct{})
		go func() {
			defer close(done)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, chatRequest("local-model"))
		}()

		<-started

		w := httptest.NewRecorder()
		s.ServeHTTP(w, chatRequest("local-model"))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status=%d body=%q want 429", w.Code, w.Body.String())
		}

		close(release)
		<-done
	})
}

func TestServer_UnknownModelReturns404(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-model"}, ""),
		newStubRouter(nil, ""),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, chatRequest("unknown-model"))

	if w.Code != http.StatusNotFound {
		t.Errorf("status=%d want 404 body=%q", w.Code, w.Body.String())
	}
}

func TestServer_AudioAPIRoutesTaskRequest(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-audio"}, "local audio response"),
		newStubRouter(nil, ""),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, audioTaskRequest("local-audio"))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if w.Body.String() != "local audio response" {
		t.Errorf("body=%q want %q", w.Body.String(), "local audio response")
	}
}

func TestServer_AudioAPIRewritesUpstreamPath(t *testing.T) {
	var gotPath string
	local := newStubRouter([]string{"m1"}, "")
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}
	s := newTestServer(local, newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, audioTaskRequest("m1"))

	if gotPath != "/v1/tasks/run" {
		t.Errorf("upstream path = %q, want /v1/tasks/run", gotPath)
	}
}

func TestServer_UnknownPathReturns404(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))

	if w.Code != http.StatusNotFound {
		t.Errorf("status=%d want 404", w.Code)
	}
}

func TestServer_RouteVideoCreate_MultipartModelField(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-model"}, `{"id":"video-123","status":"queued"}`),
		newStubRouter(nil, ""),
	)

	for _, path := range []string{"/v1/videos", "/v1/videos/sync"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, multipartRequest(path, "local-model"))

		if w.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%q", path, w.Code, w.Body.String())
		}
	}
}

func TestServer_RouteVideoStatus_QueryParamModel(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-model"}, `{"id":"video-123","status":"completed"}`),
		newStubRouter(nil, ""),
	)

	for _, path := range []string{
		"/v1/videos?model=local-model",
		"/v1/videos/video-123?model=local-model",
		"/v1/videos/video-123/content?model=local-model",
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

		if w.Code != http.StatusOK {
			t.Errorf("%s: status=%d body=%q", path, w.Code, w.Body.String())
		}
	}
}

func TestServer_RouteVideoDelete_QueryParamModel(t *testing.T) {
	s := newTestServer(
		newStubRouter([]string{"local-model"}, ""),
		newStubRouter(nil, ""),
	)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/v1/videos/video-123?model=local-model", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
}

func TestServer_Health(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	for _, path := range []string{"/health", "/wol-health"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || w.Body.String() != "OK" {
			t.Errorf("%s: status=%d body=%q", path, w.Code, w.Body.String())
		}
	}
}

// A passing preflight does not let a browser read the response; the actual
// response needs the header too. Without it a cross-origin GET /running is
// fetched and then discarded, which is what broke browser dashboards.
func TestServer_CORSActualResponse(t *testing.T) {
	s := newTestServer(newStubRouter([]string{"m1"}, ""), newStubRouter(nil, ""))

	req := httptest.NewRequest(http.MethodGet, "/running", nil)
	req.Header.Set("Origin", "http://example.com")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d want 200", w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin=%q want * on the actual response", got)
	}
}

func TestServer_Unload(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	s := newTestServer(local, newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/unload", nil))

	if w.Code != http.StatusOK || w.Body.String() != "OK" {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if got := local.unloadCalls.Load(); got != 1 {
		t.Errorf("unloadCalls=%d want 1", got)
	}
	if len(local.unloadModels) != 0 {
		t.Errorf("unloadModels=%v want empty for unload all", local.unloadModels)
	}
	if local.unloadTimeout != 0 {
		t.Errorf("unloadTimeout=%v want 0 (use configured timeouts)", local.unloadTimeout)
	}
}

func TestServer_Running(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "")
	local.running = map[string]process.ProcessState{"m1": process.StateReady}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{
		"m1": {
			Cmd:         "llama-server",
			Proxy:       "http://localhost:9999",
			UnloadAfter: 300,
			Name:        "Model One",
			Description: "the first model",
		},
	}}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/running", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}

	var resp struct {
		Running []runningModel `json:"running"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v body=%q", err, w.Body.String())
	}
	if len(resp.Running) != 1 {
		t.Fatalf("running=%v want 1 entry", resp.Running)
	}
	want := runningModel{
		Model:       "m1",
		State:       "ready",
		Cmd:         "llama-server",
		Proxy:       "http://localhost:9999",
		TTL:         300,
		Name:        "Model One",
		Description: "the first model",
	}
	if resp.Running[0] != want {
		t.Errorf("got %+v want %+v", resp.Running[0], want)
	}
}

// TestServer_Preload verifies preload success follows the model's process
// state rather than the upstream's response to GET /.
func TestServer_Preload(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		state   process.ProcessState
		success bool
	}{
		{"ready, upstream has no route for /", http.StatusNotFound, process.StateReady, true},
		{"ready, upstream serves /", http.StatusOK, process.StateReady, true},
		{"failed to start", http.StatusBadGateway, "", false},
		{"not ready", http.StatusOK, process.StateStarting, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			local := newStubRouter([]string{"m1"}, "")
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				if tt.state != "" {
					local.running = map[string]process.ProcessState{"m1": tt.state}
				}
				w.WriteHeader(tt.status)
			}
			s := newTestServer(local, newStubRouter(nil, ""))
			s.cfg = config.Config{Hooks: config.HooksConfig{
				OnStartup: config.HookOnStartup{Preload: []string{"m1"}},
			}}

			got := make(chan swaputil.ModelPreloadedEvent, 1)
			cancel := event.On(func(e swaputil.ModelPreloadedEvent) { got <- e })
			defer cancel()

			s.startPreload()

			select {
			case e := <-got:
				if e.ModelName != "m1" || e.Success != tt.success {
					t.Errorf("event=%+v want {ModelName:m1 Success:%v}", e, tt.success)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("preload event not received")
			}
		})
	}
}

func TestServer_StartPreload_IdempotentAndSkipsAfterShutdown(t *testing.T) {
	t.Run("idempotent", func(t *testing.T) {
		var calls atomic.Int32
		local := newStubRouter([]string{"m1"}, "ok")
		local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			local.running = map[string]process.ProcessState{"m1": process.StateReady}
			w.WriteHeader(http.StatusOK)
		}
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{Hooks: config.HooksConfig{
			OnStartup: config.HookOnStartup{Preload: []string{"m1"}},
		}}

		got := make(chan swaputil.ModelPreloadedEvent, 2)
		cancel := event.On(func(e swaputil.ModelPreloadedEvent) { got <- e })
		defer cancel()

		s.StartPreload()
		s.StartPreload()

		select {
		case e := <-got:
			if e.ModelName != "m1" || !e.Success {
				t.Fatalf("event=%+v want success for m1", e)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("preload event not received")
		}
		if err := s.Shutdown(time.Second); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("preload calls=%d want 1", n)
		}
	})

	t.Run("skipped after shutdown", func(t *testing.T) {
		var calls atomic.Int32
		local := newStubRouter([]string{"m1"}, "ok")
		local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{Hooks: config.HooksConfig{
			OnStartup: config.HookOnStartup{Preload: []string{"m1"}},
		}}

		if err := s.Shutdown(time.Second); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		s.StartPreload()
		s.preloadMu.Lock()
		started := s.preloadStarted
		s.preloadMu.Unlock()
		if started {
			t.Fatal("preloadStarted=true after Shutdown, want false")
		}
		if n := calls.Load(); n != 0 {
			t.Fatalf("preload calls after shutdown=%d want 0", n)
		}
	})

	t.Run("shutdown cancels and waits for inflight preload", func(t *testing.T) {
		started := make(chan struct{})
		var handlerDone atomic.Bool
		local := newStubRouter([]string{"m1", "m2"}, "ok")
		local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-started:
			default:
				close(started)
			}
			<-r.Context().Done()
			time.Sleep(25 * time.Millisecond)
			handlerDone.Store(true)
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{Hooks: config.HooksConfig{
			OnStartup: config.HookOnStartup{Preload: []string{"m1", "m2"}},
		}}

		got := make(chan swaputil.ModelPreloadedEvent, 2)
		cancel := event.On(func(e swaputil.ModelPreloadedEvent) { got <- e })
		defer cancel()

		s.StartPreload()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("preload did not start")
		}

		if err := s.Shutdown(time.Second); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if !handlerDone.Load() {
			t.Fatal("Shutdown returned before inflight preload goroutine finished")
		}
		select {
		case e := <-got:
			t.Fatalf("unexpected preload event during shutdown: %+v", e)
		default:
		}
	})
}

func TestServer_NewDoesNotAutoPreload(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
hooks:
  on_startup:
    preload: [m1]
models:
  m1:
    cmd: serve --port ${PORT}
    proxy: http://127.0.0.1:1
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	s, err := New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, BuildInfo{}, nil, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Shutdown(time.Second)

	s.preloadMu.Lock()
	started := s.preloadStarted
	s.preloadMu.Unlock()
	if started {
		t.Fatal("New started preload before StartPreload was called")
	}
}

// TestServer_New_OnStartupProfile verifies New activates the configured startup profile.
func TestServer_New_OnStartupProfile(t *testing.T) {
	discard := logmon.NewGroup(io.Discard, true, true, true)
	cfg := config.Config{HealthCheckTimeout: 15}
	cfg.Profiles = map[string]config.ProfileConfig{
		"coding": {Pins: map[string]string{"llm-code": "model"}},
	}
	cfg.Hooks.OnStartup.Profile = "coding"
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil)
	if err != nil {
		t.Fatalf("New (startup profile): %v", err)
	}
	if got := s.ActiveProfile(); got != "coding" {
		t.Fatalf("ActiveProfile()=%q want %q", got, "coding")
	}
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestServer_Shutdown_StopsRoutersAndIsIdempotent(t *testing.T) {
	local := newStubRouter([]string{"local-model"}, "")
	peer := newStubRouter(nil, "")
	s := newTestServer(local, peer)

	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := s.Shutdown(time.Second); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if got := local.shutdownCalls.Load(); got != 1 {
		t.Errorf("local shutdownCalls=%d want 1", got)
	}
	if got := peer.shutdownCalls.Load(); got != 1 {
		t.Errorf("peer shutdownCalls=%d want 1", got)
	}
}

func TestServer_LogStream_ModelID(t *testing.T) {
	buf := logmon.NewWriter(io.Discard)
	buf.Write([]byte("hello from model"))

	local := newStubRouter([]string{"mymodel"}, "")
	local.loggers = map[string]*logmon.Monitor{"mymodel": buf}

	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{"mymodel": {}}}

	// Pre-cancel the context so the streaming loop exits immediately after
	// flushing history.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := httptest.NewRequest(http.MethodGet, "/logs/stream/mymodel", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if got := w.Body.String(); got != "hello from model" {
		t.Errorf("body=%q want %q", got, "hello from model")
	}
}

func TestServer_LogStream_UnknownID_Returns400(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/logs/stream/no-such-model", nil))

	if w.Code != http.StatusBadRequest {
		t.Errorf("status=%d want 400", w.Code)
	}
}

func TestProxy_ConfiguredVoicesOverrideUpstream(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"tts":      {Capabilities: config.ModelCapConfig{Voices: []string{"voicea", "voiceb", "voicec"}}},
		"tts-none": {},
	}}
	local := newStubRouter([]string{"tts", "tts-none"}, "upstream")
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))

	t.Run("configured voices are returned", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/audio/voices?model=tts", nil))

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		var got struct {
			Voices []string `json:"voices"`
			Model  string   `json:"model"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if strings.Join(got.Voices, ",") != "voicea,voiceb,voicec" || got.Model != "tts" {
			t.Errorf("unexpected body: %s", w.Body.String())
		}
	})

	t.Run("model without voices goes to upstream", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/audio/voices?model=tts-none", nil))

		if w.Body.String() != "upstream" {
			t.Errorf("body = %q, want upstream", w.Body.String())
		}
	})
}
