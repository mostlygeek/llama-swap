package server

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/docagent"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/assert"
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
	onUnload      func()
	loggers       map[string]*logmon.Monitor
	evictions     map[string]router.Eviction
	evictionsErr  error
}

func newStubRouter(models []string, response string) *stubRouter {
	m := make(map[string]bool, len(models))
	for _, id := range models {
		m[id] = true
	}
	return &stubRouter{models: m, response: response}
}

func (s *stubRouter) Handles(model string) bool                 { return s.models[model] }
func (s *stubRouter) CatalogStatus() []router.PeerCatalogStatus { return nil }
func (s *stubRouter) RefreshCatalog(context.Context, string) (bool, error) {
	return false, nil
}
func (s *stubRouter) Shutdown(_ time.Duration) error { s.shutdownCalls.Add(1); return nil }
func (s *stubRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.serveHTTP != nil {
		s.serveHTTP(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(s.response))
}

func (s *stubRouter) RunningModels() map[string]process.ProcessState { return s.running }
func (s *stubRouter) RunningStatus() map[string]process.Status {
	out := make(map[string]process.Status, len(s.running))
	for id, st := range s.running {
		out[id] = process.Status{State: st, ReadySince: s.readySince[id], Loading: s.loading[id]}
	}
	return out
}
func (s *stubRouter) Evictions(_ context.Context, targets ...string) (map[string]router.Eviction, error) {
	if s.evictionsErr != nil {
		return nil, s.evictionsErr
	}
	out := make(map[string]router.Eviction, len(targets))
	for _, target := range targets {
		if e, ok := s.evictions[target]; ok {
			out[target] = e
		}
	}
	return out, nil
}
func (s *stubRouter) Unload(timeout time.Duration, models ...string) {
	s.unloadCalls.Add(1)
	s.unloadTimeout = timeout
	s.unloadModels = append([]string(nil), models...)
	if s.onUnload != nil {
		s.onUnload()
	}
}
func (s *stubRouter) SetStartGate(func(string) error) {}
func (s *stubRouter) ProcessLogger(modelID string) (*logmon.Monitor, bool) {
	if s.loggers != nil {
		if lg, ok := s.loggers[modelID]; ok {
			return lg, true
		}
	}
	return nil, false
}

// newTestServer wires a Server with stub routers and a built mux.
func newTestServer(local router.LocalRouter, peer router.PeerRouter) *Server {
	return newTestServerWithConfig(config.Config{}, local, peer)
}

// newTestServerWithConfig is newTestServer with a caller-supplied config, for
// tests that exercise config-driven middleware wiring in routes().
// mustAuthHooks builds cfg's auth chain the way New does, for tests that
// assemble a Server by hand.
func mustAuthHooks(cfg config.Config) []auth.Hook {
	hooks, err := auth.NewHooks(cfg.EffectiveAuth(), nil)
	if err != nil {
		panic(err)
	}
	return hooks
}

func newTestServerWithConfig(cfg config.Config, local router.LocalRouter, peer router.PeerRouter) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	logs := logmon.NewGroup(io.Discard, true, true, true)
	proxylog := logs.ProxyLogs
	st, err := sqlite.New("", "")
	if err != nil {
		panic(err)
	}
	s := &Server{
		cfg:         cfg,
		authHooks:   mustAuthHooks(cfg),
		uiSessions:  newUISessions(cfg.UI.Session),
		logs:        logs,
		inflight:    newInflightTracker(),
		metrics:     newMetricsMonitor(proxylog, 0, 0, st),
		store:       st,
		capcompat:   capcompat.New(st.Cache(), proxylog),
		local:       local,
		peer:        peer,
		tasks:       async.NewTracker(proxylog),
		shutdownCtx: ctx,
		shutdownFn:  cancel,
		locks:       lock.New(st.KeyValue()),
	}
	s.routes()
	return s
}

// newTestServerWithReference is newTestServer plus an indexed documentation
// library, for the /api/mcp tests. Handlers read s.reference at request time,
// so no re-registration is needed.
func newTestServerWithReference(local router.LocalRouter, peer router.PeerRouter, fsys fs.FS) *Server {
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
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	mm := newMetricsMonitor(logger, maxMetrics, captureBufferMB, st)
	// Cleanups run last-in first-out, so the pruner stops before the store
	// closes.
	t.Cleanup(func() { mm.Close() })
	return mm
}

func metricsEntries(t *testing.T, mm *metricsMonitor) []ActivityLogEntry {
	t.Helper()
	page, err := mm.store.Activity().List(context.Background(), store.ActivityQuery{Limit: 1000, Page: 1})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	mm.overlayCaptureState(page.Data)
	return page.Data
}

func chatRequest(model string) *http.Request {
	body := strings.NewReader(`{"model":"` + model + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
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
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil, nil)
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
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil, nil)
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

func TestServer_GlobalConcurrencyLimitUpstream(t *testing.T) {
	chat := func() *http.Request { return chatRequest("local-model") }
	upstream := func(method, path string) func() *http.Request {
		return func() *http.Request {
			return httptest.NewRequest(method, "/upstream/local-model"+path, strings.NewReader(`{}`))
		}
	}
	upgrade := func(method, path string, handshake bool) func() *http.Request {
		return func() *http.Request {
			r := httptest.NewRequest(method, "/upstream/local-model"+path, nil)
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			if handshake {
				r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
				r.Header.Set("Sec-WebSocket-Version", "13")
			}
			return r
		}
	}
	ignoreWS := config.CompatConfig{IgnoreWebsockets: true}
	assetsOnly := []*regexp.Regexp{regexp.MustCompile(`^/assets/`)}

	for _, tt := range []struct {
		name         string
		compat       config.CompatConfig
		ignorePaths  []*regexp.Regexp
		holder, next func() *http.Request
		wantNext     int
	}{
		{"upstream request holds a slot", config.CompatConfig{}, nil, upstream(http.MethodPost, "/v1/video"), chat, http.StatusTooManyRequests},
		{"upstream request is rejected when full", config.CompatConfig{}, nil, chat, upstream(http.MethodPost, "/v1/video"), http.StatusTooManyRequests},
		{"upstream GET of a custom endpoint is rejected when full", config.CompatConfig{}, nil, chat, upstream(http.MethodGet, "/v1/video"), http.StatusTooManyRequests},
		{"upstream websocket holds a slot while open", config.CompatConfig{}, nil, upgrade(http.MethodGet, "/ws", true), upstream(http.MethodPost, "/v1/video"), http.StatusTooManyRequests},
		{"ignored upstream websocket holds no slot", ignoreWS, nil, upgrade(http.MethodGet, "/ws", true), upstream(http.MethodPost, "/v1/video"), http.StatusOK},
		{"POST with upgrade headers is not an ignored websocket", ignoreWS, nil, chat, upgrade(http.MethodPost, "/ws", true), http.StatusTooManyRequests},
		{"GET with an incomplete upgrade is not an ignored websocket", ignoreWS, nil, chat, upgrade(http.MethodGet, "/v1/video", false), http.StatusTooManyRequests},
		{"parallel static assets hold no slot", config.CompatConfig{}, nil, upstream(http.MethodGet, "/app.js"), upstream(http.MethodGet, "/style.css"), http.StatusOK},
		{"static asset loads while inference holds the slot", config.CompatConfig{}, nil, chat, upstream(http.MethodHead, "/app.js"), http.StatusOK},
		{"custom ignorePaths decide which paths hold no slot", config.CompatConfig{}, assetsOnly, chat, upstream(http.MethodGet, "/assets/app"), http.StatusOK},
		{"a path outside custom ignorePaths is rejected when full", config.CompatConfig{}, assetsOnly, chat, upstream(http.MethodGet, "/data.json"), http.StatusTooManyRequests},
		{"POST to an ignored path is rejected when full", config.CompatConfig{}, nil, chat, upstream(http.MethodPost, "/app.js"), http.StatusTooManyRequests},
		{"upgrade to an ignored path is rejected when full", config.CompatConfig{}, nil, chat, func() *http.Request {
			r := upstream(http.MethodGet, "/app.js")()
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "h2c")
			return r
		}, http.StatusTooManyRequests},
		{"bare model path is still redirected when full", config.CompatConfig{}, nil, chat, upstream(http.MethodGet, ""), http.StatusMovedPermanently},
		{"unknown model is still 404 when full", config.CompatConfig{}, nil, chat, func() *http.Request { return httptest.NewRequest(http.MethodGet, "/upstream/nope/v1", nil) }, http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			started := make(chan struct{})
			var calls atomic.Int32
			local := newStubRouter([]string{"local-model"}, "")
			local.running = map[string]process.ProcessState{"local-model": process.StateReady}
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				w.WriteHeader(http.StatusOK)
			}
			ignorePaths := tt.ignorePaths
			if ignorePaths == nil {
				ignorePaths = config.DefaultUpstreamIgnorePaths()
			}
			s := newTestServerWithConfig(
				config.Config{
					GlobalConcurrencyLimit: 1,
					Models:                 map[string]config.ModelConfig{"local-model": {Compat: tt.compat}},
					Upstream:               config.UpstreamConfig{IgnorePaths: ignorePaths},
				},
				local,
				newStubRouter(nil, ""),
			)
			t.Cleanup(func() { s.store.Close() })

			done := make(chan struct{})
			go func() {
				defer close(done)
				s.ServeHTTP(httptest.NewRecorder(), tt.holder())
			}()
			select {
			case <-started:
			case <-done:
				t.Fatal("holder request finished before reaching the router")
			}

			w := httptest.NewRecorder()
			s.ServeHTTP(w, tt.next())
			close(release)
			<-done

			if w.Code != tt.wantNext {
				t.Fatalf("status=%d body=%q want %d", w.Code, w.Body.String(), tt.wantNext)
			}
			// Only an admitted request may reach the router; a rejected one
			// would start or swap its model there.
			wantCalls := int32(1)
			if tt.wantNext == http.StatusOK {
				wantCalls = 2
			}
			if got := calls.Load(); got != wantCalls {
				t.Errorf("router calls = %d, want %d", got, wantCalls)
			}
		})
	}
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

			s.StartPreload()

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
		t.Fatalf("sqlite.New: %v", err)
	}
	defer st.Close()
	s, err := New(cfg, discard, nil, st, BuildInfo{}, nil, nil, nil)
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

func TestServer_MeteredTask(t *testing.T) {
	tests := []struct {
		path    string
		want    hint.Task
		metered bool
	}{
		{"/v1/chat/completions", hint.TaskChat, true},
		{"/v1/completions", hint.TaskChat, true},
		{"/v1/messages", hint.TaskChat, true},
		{"/infill", hint.TaskChat, true},
		{"/v/chat/completions", hint.TaskChat, true},
		{"/v1/embeddings", hint.TaskEmbedding, true},
		{"/v1/rerank", hint.TaskRerank, true},
		{"/v1/messages/count_tokens", hint.TaskTokenCount, true},
		{"/v1/images/generations", hint.TaskImageGeneration, true},
		{"/sdapi/v1/img2img", hint.TaskImageEdit, true},
		{"/v1/audio/speech", hint.TaskSpeech, true},
		{"/v1/audio/transcriptions", hint.TaskTranscription, true},
		{"/v1/systemone", hint.TaskDecision, true},
		{"/audioapi/v1/tasks/run", hint.TaskAudio, true},
		{"/v1/realtime", hint.TaskRealtime, true},
		// listing endpoints are not inference
		{"/v1/audio/voices", "", false},
		{"/v1/models", "", false},
		{"/props", "", false},
	}
	for _, tt := range tests {
		task, metered := meteredTask(tt.path)
		assert.Equal(t, tt.metered, metered, "metered %s", tt.path)
		assert.Equal(t, tt.want, task, "task %s", tt.path)
	}
}
