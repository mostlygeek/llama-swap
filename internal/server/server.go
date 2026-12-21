package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/docagent"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/ollama"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Server owns the HTTP mux, cross-cutting middleware, and the local/peer model
// dispatch. It supersedes router.Server: it builds the local and peer routers
// directly and dispatches between them itself.
type Server struct {
	cfg config.Config

	logs *logmon.Group

	perf     *perf.Monitor
	inflight *inflightTracker
	metrics  *metricsMonitor
	store    store.Store
	build    BuildInfo
	hardware *hw.HardwareSnapshot

	// reference is llama-swap's own embedded documentation, served to the
	// Playground's agentic chat and to external MCP clients through /api/mcp.
	// It is immutable and independent of cfg, so the same library is shared
	// across the Server instances a hot config reload creates. A nil value
	// disables the endpoint; Docs methods are nil-receiver safe.
	reference *docagent.Docs

	// capcompat holds model capabilities discovered from upstream servers.
	// It is refreshed when a model becomes ready and read by /v1/models, so
	// an unloaded model still advertises what it can do. A nil value disables
	// discovery; Service methods are nil-receiver safe.
	capcompat *capcompat.Service

	// capcompatCancel unsubscribes the process-state listener that drives
	// discovery. The event dispatcher is process-wide, so a hot config reload
	// would otherwise leave the retired Server probing alongside the new one.
	capcompatCancel context.CancelFunc

	// restore reloads hooks.on_unload.restore models after other models stop.
	// nil when the hook is not configured. See restore.go.
	restore *restorer
	// restoreArmed makes startRestore idempotent: StartPreload may be called
	// more than once and must not stack event subscriptions.
	restoreArmed atomic.Bool

	// tools is the MCP tool surface served at /api/mcp. Providers are
	// aggregated here rather than enumerated in the handler, so a future
	// provider that proxies an upstream MCP endpoint plugs in without
	// touching the transport.
	tools *mcptools.Registry

	profileMu     sync.RWMutex
	activeProfile string

	local router.LocalRouter
	peer  router.Router

	mux     *http.ServeMux
	handler http.Handler

	// translatedDispatch is the model-dispatch pipeline (request-body filters +
	// token metrics + local/peer routing) used by the Anthropic and Ollama
	// compatibility handlers. Those handlers wrap the response writer outside
	// this chain so metrics records the raw OpenAI bytes while the client
	// receives the translated shape. Auth + in-flight tracking are applied by
	// the outer route chain, not here.
	translatedDispatch http.Handler

	shutdownCtx    context.Context
	shutdownFn     context.CancelFunc
	shuttingDown   atomic.Bool
	preloadMu      sync.Mutex
	preloadStarted bool
	preloadWg      sync.WaitGroup
	tailcatAddress atomic.Pointer[string]
}

func (s *Server) SetTailcatAddress(address string) {
	value := address
	s.tailcatAddress.Store(&value)
}

func (s *Server) TailcatAddress() string {
	if value := s.tailcatAddress.Load(); value != nil {
		return *value
	}
	return ""
}

type tailcatRequestContextKey struct{}

func isTailcatRequest(ctx context.Context) bool {
	marked, _ := ctx.Value(tailcatRequestContextKey{}).(bool)
	return marked
}

// ActiveProfile returns the active runtime profile, or an empty string when no
// profile is active.
func (s *Server) ActiveProfile() string {
	s.profileMu.RLock()
	defer s.profileMu.RUnlock()
	return s.activeProfile
}

// setActiveProfile updates the runtime selection. An empty name deactivates
// profiles. It returns whether the selection changed.
func (s *Server) setActiveProfile(name string) (bool, error) {
	if name != "" {
		if _, ok := s.cfg.Profiles[name]; !ok {
			return false, fmt.Errorf("profile %q not found", name)
		}
	}
	s.profileMu.Lock()
	if s.activeProfile == name {
		s.profileMu.Unlock()
		return false, nil
	}
	s.activeProfile = name
	s.profileMu.Unlock()

	s.logs.ProxyLogs.Infof("active profile changed to %q", name)
	event.Emit(swaputil.ProfileChangedEvent{Active: name})
	return true, nil
}

// modelPostJSONRoutes are endpoints with a model id in the JSON request body.
var modelPostJSONRoutes = []string{
	"/v1/chat/completions",
	"/v1/responses",
	"/v1/completions",
	"/v1/messages",
	"/v1/messages/count_tokens",
	"/v1/embeddings",
	"/reranking",
	"/rerank",
	"/v1/rerank",
	"/v1/reranking",
	"/infill",
	"/completion",
	"/v1/audio/speech",
	"/v1/audio/voices",
	"/v1/images/generations",
	"/sdapi/v1/txt2img",
	"/sdapi/v1/img2img",
	"/v1/systemone",

	// audio.cpp generic task API
	"/audioapi/v1/tasks/run",

	// versionless routes, the /v/ is stripped before the request is forwarded upstream
	// see issue #728
	"/v/chat/completions",
	"/v/responses",
	"/v/completions",
	"/v/messages",
	"/v/messages/count_tokens",
	"/v/embeddings",
	"/v/rerank",
	"/v/reranking",
}

// modelPostFormRoutes are multipart/form-data endpoints with a model id in the form data
var modelPostFormRoutes = []string{
	"/v1/audio/transcriptions",
	"/v1/images/edits",
	"/v1/videos",
	"/v1/videos/sync",
}

// modelGetRoutes are model-dispatched GET endpoints (the model arrives as a
// query parameter).
var modelGetRoutes = []string{
	"/v1/audio/voices",
	"/sdapi/v1/loras",
	"/props",
	"/v1/videos",
	"/v1/videos/{video_id}",
	"/v1/videos/{video_id}/content",
}

// modelDeleteRoutes are model-dispatched DELETE endpoints. Like modelGetRoutes,
// the model arrives as a query parameter since the resource id alone (e.g. a
// video job id) doesn't identify which backend created it.
var modelDeleteRoutes = []string{
	"/v1/videos/{video_id}",
}

// meteredRoutes maps every endpoint the metrics middleware records to the
// kind of inference it performs (upstream #1292). A path is metered if and
// only if it is listed here, so the table is both the gate and the task
// label. Listing-only endpoints such as /v1/audio/voices, /props and
// /sdapi/v1/loras are left out. This replaces upstream's map minus the
// /v1/realtime websocket route, which this fork does not carry yet.
var meteredRoutes = map[string]hint.Task{
	"/v1/chat/completions": hint.TaskChat,
	"/v1/responses":        hint.TaskChat,
	"/v1/completions":      hint.TaskChat,
	"/v1/messages":         hint.TaskChat,
	"/completion":          hint.TaskChat,
	"/infill":              hint.TaskChat,

	"/v1/embeddings": hint.TaskEmbedding,

	"/rerank":       hint.TaskRerank,
	"/reranking":    hint.TaskRerank,
	"/v1/rerank":    hint.TaskRerank,
	"/v1/reranking": hint.TaskRerank,

	"/v1/messages/count_tokens": hint.TaskTokenCount,

	"/v1/images/generations": hint.TaskImageGeneration,
	"/sdapi/v1/txt2img":      hint.TaskImageGeneration,
	"/v1/images/edits":       hint.TaskImageEdit,
	"/sdapi/v1/img2img":      hint.TaskImageEdit,

	"/v1/audio/speech":         hint.TaskSpeech,
	"/v1/audio/transcriptions": hint.TaskTranscription,

	"/v1/systemone":          hint.TaskDecision,
	"/audioapi/v1/tasks/run": hint.TaskAudio,

	// fork extension: video generation endpoints (upstream PR #991-era
	// surface, no upstream task constant exists)
	"/v1/videos":                    hint.TaskVideo,
	"/v1/videos/sync":               hint.TaskVideo,
	"/v1/videos/{video_id}":         hint.TaskVideo,
	"/v1/videos/{video_id}/content": hint.TaskVideo,

	// versionless routes, see issue #728
	"/v/chat/completions":      hint.TaskChat,
	"/v/responses":             hint.TaskChat,
	"/v/completions":           hint.TaskChat,
	"/v/messages":              hint.TaskChat,
	"/v/messages/count_tokens": hint.TaskTokenCount,
	"/v/embeddings":            hint.TaskEmbedding,
	"/v/rerank":                hint.TaskRerank,
	"/v/reranking":             hint.TaskRerank,
}

// meteredTask reports the task for a metered endpoint path, and whether the
// path is metered at all.
func meteredTask(path string) (hint.Task, bool) {
	task, ok := meteredRoutes[path]
	return task, ok
}

// BuildInfo carries version metadata surfaced by GET /api/version.
type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

func New(cfg config.Config, logs *logmon.Group, perfMon *perf.Monitor, st store.Store, build BuildInfo, hardware *hw.HardwareSnapshot, refs *docagent.Docs) (*Server, error) {
	var local router.LocalRouter
	var err error

	switch cfg.Routing.Router.Use {
	case "matrix":
		local, err = router.NewMatrix(cfg, logs)
		if err != nil {
			return nil, fmt.Errorf("creating matrix router: %w", err)
		}
	default: // "group"
		local, err = router.NewGroup(cfg, logs)
		if err != nil {
			return nil, fmt.Errorf("creating group router: %w", err)
		}
	}

	peer, err := router.NewPeer(cfg, logs.ProxyLogs)
	if err != nil {
		return nil, fmt.Errorf("creating peer router: %w", err)
	}

	if st == nil {
		return nil, fmt.Errorf("store is required")
	}

	shutdownCtx, shutdownFn := context.WithCancel(context.Background())
	s := &Server{
		cfg:           cfg,
		logs:          logs,
		perf:          perfMon,
		inflight:      newInflightTracker(),
		store:         st,
		build:         build,
		hardware:      hardware,
		reference:     refs,
		activeProfile: cfg.Hooks.OnStartup.Profile,
		local:         local,
		peer:          peer,
		shutdownCtx:   shutdownCtx,
		shutdownFn:    shutdownFn,
	}
	s.capcompat = capcompat.New(st.Cache(), logs.ProxyLogs)
	s.capcompatCancel = event.On(s.onProcessStateChange)
	// The metrics monitor resolves each model's detected upstream at record
	// time, after capcompat has cached it.
	s.metrics = newMetricsMonitor(logs.ProxyLogs, cfg.MetricsMaxInMemory, cfg.CaptureBuffer, st, s.upstreamHint)

	// SysProvider is constructed here because this is where perf and hardware
	// are in scope; wiring those in later is a change to internal/mcptools.
	tools, err := mcptools.New(
		docagent.NewDocsProvider(refs),
		mcptools.NewSysProvider(nil),
		config.NewConfigProvider(cfg),
	)
	if err != nil {
		return nil, fmt.Errorf("building the MCP tool registry: %w", err)
	}
	s.tools = tools

	s.routes()
	return s, nil
}

// StartPreload launches background preloading for Hooks.OnStartup.Preload so
// configured models are warm before the first real request. Callers should
// invoke it only once the server is ready to claim upstream ports and GPUs
// (for example, after the previous server finishes Shutdown during a config
// reload). Safe to call repeatedly; a no-op once Shutdown has begun.
//
// This also arms the hooks.on_unload.restore hook: arming here (rather than
// in New) means a replacement server starts listening for stop events only
// after the old server finished shutting down, so a reload's teardown does
// not seed a spurious restore pass.
func (s *Server) StartPreload() {
	s.startRestore()
	s.startPreload()
}

// localPeerHandler dispatches a model-routed request to the local or peer
// router. The model is resolved once via swaputil.FetchContext.
func (s *Server) localPeerHandler(w http.ResponseWriter, r *http.Request) {
	stripVersionPrefix(r)
	stripAudioAPIPrefix(r)

	data, err := swaputil.FetchContext(r, s.cfg)
	if err != nil {
		swaputil.SendError(w, r, swaputil.ErrNoModelInContext)
		return
	}

	if s.serveConfiguredVoices(w, r, data.ModelID) {
		return
	}

	// Tell the metrics layer where the request went (upstream #1292). The
	// hint context exists only when the metrics middleware created it.
	if h := hint.From(r.Context()); h != nil {
		if s.local.Handles(data.ModelID) {
			h.Route = hint.RouteLocal
		} else if s.peer.Handles(data.ModelID) {
			h.Route = hint.RoutePeer
			peerID := data.ModelID
			if resolved, _, ok := s.cfg.ResolvePeerModel(data.ModelID); ok {
				peerID = resolved
			}
			h.PeerID = peerID
			// The peer's proxy host names the remote provider (api.openai.com
			// → OpenAI and friends); local peers stay Unknown and the auto
			// extractor reads every format it knows.
			if peer, ok := s.cfg.Peers[peerID]; ok {
				h.Upstream = hint.ForURL(peer.ProxyURL)
			}
		}
	}

	switch {
	case s.local.Handles(data.ModelID):
		s.logs.ProxyLogs.Debugf("dispatch: using local process for model: %s", data.ModelID)
		s.local.ServeHTTP(w, r)
	case s.peer.Handles(data.ModelID):
		s.logs.ProxyLogs.Debugf("dispatch: using peer for model: %s", data.ModelID)
		s.peer.ServeHTTP(w, r)
	default:
		swaputil.SendError(w, r, router.ErrNoRouterFound)
	}
}

// serveConfiguredVoices answers GET /v1/audio/voices from the model's
// capabilities.voices when it is set, without starting the model or contacting
// the upstream. It reports whether it wrote the response.
func (s *Server) serveConfiguredVoices(w http.ResponseWriter, r *http.Request, modelID string) bool {
	if r.Method != http.MethodGet || r.URL.Path != "/v1/audio/voices" {
		return false
	}
	mc, ok := s.cfg.Models[modelID]
	if !ok || len(mc.Capabilities.Voices) == 0 {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"voices": mc.Capabilities.Voices,
		"model":  modelID,
	})
	return true
}

// stripVersionPrefix rewrites versionless /v/... requests to their /... form
// before forwarding upstream (issue #728).
func stripVersionPrefix(r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/v/") {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/v")
	}
}

// stripAudioAPIPrefix rewrites /audioapi/... requests to their /... form
// before forwarding upstream, so /audioapi/v1/tasks/run reaches the upstream
// as /v1/tasks/run.
func stripAudioAPIPrefix(r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/audioapi") {
		r.URL.Path = strings.TrimPrefix(r.URL.Path, "/audioapi")
	}
}

// routes builds the mux, registers every route, and wraps the mux with the
// global CORS middleware.
func (s *Server) routes() {

	authMW := CreateAuthMiddleware(s.cfg)
	modelMWs := []chain.Middleware{authMW, createContentTypeMiddleware()}
	// globalConcurrencyLimit guards the top of the inference chain; a limit of
	// 0 (the default) means no limit, so the handler is left out of the chain
	// entirely rather than wrapping every request in a no-op semaphore.
	if s.cfg.GlobalConcurrencyLimit > 0 {
		modelMWs = append(modelMWs, CreateConcurrencyLimitMiddleware(s.cfg.GlobalConcurrencyLimit))
	}
	modelMWs = append(modelMWs,
		CreateProfileMiddleware(s),
		CreateSelectorMiddleware(s),
		CreateRequestContextMiddleware(s.cfg),
		CreateInflightMiddleware(s.inflight, s.cfg),
		CreateFilterMiddleware(s.cfg),
		CreateFormFilterMiddleware(s.cfg),
		CreateMetricsMiddleware(s.metrics, s.cfg),
	)
	modelChain := chain.New(modelMWs...)
	// Custom endpoints only need auth.
	apiChain := chain.New(authMW)

	mux := http.NewServeMux()
	dispatch := http.HandlerFunc(s.localPeerHandler)

	// translatedDispatch applies the request-body filters and token metrics
	// before routing, but not auth/in-flight (the Anthropic/Ollama route chains
	// own those). The handlers wrap the response writer outside this chain so
	// metrics tees the raw OpenAI bytes while the client sees the translated
	// shape. Content-type normalization runs first so the filters and the
	// translation handlers see the same body format the model chain does
	// (fork extension of upstream #1194 to the translated routes).
	s.translatedDispatch = chain.New(
		createContentTypeMiddleware(),
		CreateFilterMiddleware(s.cfg),
		CreateFormFilterMiddleware(s.cfg),
		CreateMetricsMiddleware(s.metrics, s.cfg),
	).Then(dispatch)

	// Anthropic Messages API. /v1/messages and /v/messages are intercepted for
	// OpenAI<->Anthropic translation (auth + in-flight only; translation and
	// metrics happen inside the handler). Their count_tokens variants stay plain
	// model-dispatched pass-through.
	anthropicChain := chain.New(authMW, CreateInflightMiddleware(s.inflight, s.cfg))
	for _, path := range modelPostJSONRoutes {
		if path == "/v1/messages" || path == "/v/messages" {
			mux.Handle("POST "+path, anthropicChain.ThenFunc(s.handleAnthropicMessages))
			continue
		}
		mux.Handle("POST "+path, modelChain.Then(dispatch))
	}
	for _, path := range modelPostFormRoutes {
		mux.Handle("POST "+path, modelChain.Then(dispatch))
	}
	for _, path := range modelGetRoutes {
		mux.Handle("GET "+path, modelChain.Then(dispatch))
	}

	for _, path := range modelDeleteRoutes {
		mux.Handle("DELETE "+path, modelChain.Then(dispatch))
	}

	// Ollama-compatible API surface (see internal/ollama). llama-swap already
	// serves /api/version (handleAPIVersion), so SkipVersion is true. Each route
	// gets auth + in-flight tracking; translation + metrics happen inside the
	// handler via translatedDispatch. These paths are disjoint from the
	// llama-swap /api/* control endpoints registered below.
	ollamaChain := chain.New(authMW, CreateInflightMiddleware(s.inflight, s.cfg))
	registerOllama := func(method, path string, h http.HandlerFunc) {
		mux.Handle(method+" "+path, ollamaChain.ThenFunc(h))
	}
	ollama.Register(registerOllama, &ollamaDispatcher{s: s}, ollama.Options{SkipVersion: true})

	// llama-swap API + custom endpoints.
	mux.Handle("GET /v1/models", apiChain.ThenFunc(s.handleListModels))
	mux.Handle("GET /models", apiChain.ThenFunc(s.handleListModels))
	mux.Handle("GET /logs", apiChain.ThenFunc(s.handleLogs))
	mux.Handle("GET /logs/stream", apiChain.ThenFunc(s.handleLogStream))
	mux.Handle("GET /logs/stream/{logMonitorID...}", apiChain.ThenFunc(s.handleLogStream))

	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /wol-health", handleHealth)
	mux.HandleFunc("GET /{$}", handleRootRedirect)
	// Ollama clients (e.g. Enchanted via OllamaKit) probe HEAD / for
	// reachability and expect 200, like a real Ollama server. Registered
	// explicitly so it is not answered by the GET /{$} redirect.
	mux.HandleFunc("HEAD /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// Embedded UI. The hand-authored vanilla-JS SPA under ui_dist is embedded
	// via //go:embed (see ui.go); root assets referenced by index.html and the
	// PWA manifest are served from the FS root.
	mux.Handle("GET /ui/", chain.New(authMW).ThenFunc(s.handleUI))
	mux.HandleFunc("GET /favicon.ico", s.handleFavicon)
	for _, asset := range rootUIAssets {
		mux.HandleFunc("GET /"+asset, s.handleRootAsset)
	}

	// Prometheus metrics (wrapped by apiChain, matches the legacy endpoint).
	mux.Handle("GET /metrics", apiChain.ThenFunc(s.handleMetrics))

	// Operations endpoints.
	mux.Handle("GET /unload", apiChain.ThenFunc(s.handleUnload))
	mux.Handle("GET /running", apiChain.ThenFunc(s.handleRunning))
	// llama.cpp-compatible endpoint used by Open WebUI's unload control.
	mux.Handle("POST /models/unload", apiChain.ThenFunc(s.handleOpenWebUIUnload))

	// Upstream passthrough. Meter only the model-dispatched endpoints that can
	// produce token usage/timings.
	upstreamChain := apiChain.Append(
		CreateProfileMiddleware(s),
		CreateUpstreamInflightMiddleware(s.inflight, s.cfg),
		CreateMetricsMiddleware(s.metrics, s.cfg),
	)
	mux.HandleFunc("GET /upstream", handleUpstreamRedirect)
	mux.Handle("/upstream/{upstreamPath...}", upstreamChain.ThenFunc(s.handleUpstream))

	// ComfyUI compatibility passthrough. This uses the fixed comfyui_auto model,
	// whose compatibility settings are applied while loading config. A GET to
	// /ws may not start an unloaded model.
	mux.Handle("/comfyui", apiChain.ThenFunc(handleComfyUIRedirect))
	mux.Handle("/comfyui/{comfyPath...}", apiChain.ThenFunc(s.handleComfyUI))

	// audio.cpp UI passthrough. This uses the fixed audiocpp_auto model so
	// requests do not have to name a model.
	mux.Handle("/audiocpp", apiChain.ThenFunc(handleAudioCppRedirect))
	mux.Handle("/audiocpp/{audioCppPath...}", apiChain.ThenFunc(s.handleAudioCpp))

	// API group (API-key protected) consumed by the UI.
	mux.Handle("POST /api/models/unload", apiChain.ThenFunc(s.handleAPIUnloadAll))
	mux.Handle("POST /api/models/unload/{model...}", apiChain.ThenFunc(s.handleAPIUnloadModel))
	mux.Handle("GET /api/profiles", apiChain.ThenFunc(s.handleAPIProfiles))
	mux.Handle("PUT /api/profiles/active", apiChain.ThenFunc(s.handleAPIActiveProfile))
	mux.Handle("POST /api/inflight/{id}/cancel", apiChain.ThenFunc(s.handleAPICancelInflight))
	mux.Handle("GET /api/events", apiChain.ThenFunc(s.handleAPIEvents))
	mux.Handle("GET /api/events/logs", apiChain.ThenFunc(s.handleAPILogEvents))
	mux.Handle("GET /api/metrics/activity", apiChain.ThenFunc(s.handleAPIActivity))
	mux.Handle("GET /api/metrics/stats", apiChain.ThenFunc(s.handleAPIActivityStats))
	mux.Handle("GET /api/metrics/pricing", apiChain.ThenFunc(s.handleAPIMetricsPricing))
	mux.Handle("GET /api/performance", apiChain.ThenFunc(s.handleAPIPerformance))
	mux.Handle("GET /api/version", apiChain.ThenFunc(s.handleAPIVersion))
	mux.Handle("GET /api/hardware", apiChain.ThenFunc(s.handleAPIHardware))
	mux.Handle("GET /api/tailcat", apiChain.ThenFunc(s.handleAPITailcat))
	mux.Handle("GET /api/captures/{id}", apiChain.ThenFunc(s.handleAPICapture))
	mux.Handle("POST /api/captures/{id}/pin", apiChain.ThenFunc(s.handleAPICapturePin))
	mux.Handle("DELETE /api/captures/{id}/pin", apiChain.ThenFunc(s.handleAPICaptureUnpin))

	// Stateless MCP server exposing llama-swap's own documentation as tools,
	// consumed by the Playground's agentic chat and by any external MCP client.
	// Registered without a method so non-POST reaches the handler and gets a
	// 405 with Allow, rather than the mux's bare 404.
	mux.Handle("/api/mcp", apiChain.ThenFunc(s.handleAPIMCP))

	s.mux = mux
	s.handler = chain.New(CreateRequestLogMiddleware(s.logs.HttpLogs), CreateCORSMiddleware(s.cfg)).Then(mux)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// CloseStreams cancels long-lived response streams (Server-Sent Events) so a
// graceful httpServer.Shutdown can drain without blocking on them. It does not
// tear down routers; call Shutdown for that. Safe to call repeatedly.
func (s *Server) CloseStreams() {
	s.shutdownFn()
}

// Shutdown stops the local and peer routers in parallel. It is idempotent;
// repeated calls return nil without re-running shutdown.
//
// Callers must drain inflight HTTP requests (httpServer.Shutdown) before
// calling this, otherwise inflight requests 502 when their processes are torn
// down. Call CloseStreams before httpServer.Shutdown so SSE streams do not
// block the drain.
func (s *Server) Shutdown(timeout time.Duration) error {
	if !s.shuttingDown.CompareAndSwap(false, true) {
		return nil
	}
	s.shutdownFn()
	// Synchronize with any concurrent StartPreload call so preloadWg.Add(1)
	// happens-before preloadWg.Wait() below.
	s.preloadMu.Lock()
	s.preloadMu.Unlock()
	if s.capcompatCancel != nil {
		s.capcompatCancel()
	}
	s.restore.stop()

	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error

	// Server.Shutdown is a closed list: anything holding resources that is not
	// released here leaks. The tool registry is cheap today and expensive once
	// a provider holds upstream connections or subprocesses.
	if err := s.tools.Shutdown(timeout); err != nil {
		errs = append(errs, err) // nosemgrep: trailofbits.go.racy-append-to-slice.racy-append-to-slice
	}

	for _, rt := range []router.Router{s.local, s.peer} {
		if rt == nil {
			continue
		}
		wg.Add(1)
		go func(rt router.Router) {
			defer wg.Done()
			if err := rt.Shutdown(timeout); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(rt)
	}

	wg.Wait()
	s.preloadWg.Wait()
	return errors.Join(errs...)
}
