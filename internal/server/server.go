package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/chain"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/docagent"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/hw"
	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/mcptools"
	"github.com/mostlygeek/llama-swap/internal/mcptools/sourcecode"
	"github.com/mostlygeek/llama-swap/internal/perf"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server/async"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
)

// Server owns the HTTP mux, cross-cutting middleware, and the local/peer model
// dispatch. It supersedes router.Server: it builds the local and peer routers
// directly and dispatches between them itself.
type Server struct {
	cfg config.Config

	// authHooks is the auth chain built from cfg.EffectiveAuth(). New builds
	// it before anything else so a hook that fails to build leaves no side
	// effects behind.
	authHooks []auth.Hook
	// grantHooks is built from cfg.Grants alongside authHooks.
	grantHooks []auth.GrantHook
	// uiSessions is the UI's browser session, from ui.session.
	uiSessions *uiSessions

	logs *logmon.Group

	perf     perfSource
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

	// capcompatCancel unsubscribes the listener that stores what processes
	// detect about their upstream. The event dispatcher is process-wide, so a
	// hot config reload would otherwise leave the retired Server storing
	// alongside the new one.
	capcompatCancel context.CancelFunc

	// tools is the MCP tool surface served at /api/mcp. Providers are
	// aggregated here rather than enumerated in the handler, so a future
	// provider that proxies an upstream MCP endpoint plugs in without
	// touching the transport.
	tools *mcptools.Registry

	profileMu     sync.RWMutex
	activeProfile string

	// locks says which local models may not serve requests.
	locks *lock.Locks

	local router.LocalRouter
	peer  router.PeerRouter

	// tasks are the background tasks keeping their models loaded.
	tasks *async.Tracker

	mux     *http.ServeMux
	handler http.Handler
	// routeAccess maps each route pattern to the grant it needs, "" for the
	// public ones. routes() fills it; tests read it.
	routeAccess map[string]string

	shutdownCtx    context.Context
	shutdownFn     context.CancelFunc
	shuttingDown   atomic.Bool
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
}

// modelGetRoutes are model-dispatched GET endpoints (the model arrives as a
// query parameter).
var modelGetRoutes = []string{
	"/v1/audio/voices",
	"/sdapi/v1/loras",
	"/sdcpp/v1/capabilities",
	"/props",

	// websocket upgrade, OpenAI Realtime API style (?model=..., or the
	// model named by the first session.update event)
	"/v1/realtime",
}

// meteredRoutes maps every endpoint the metrics middleware records to the
// kind of inference it performs. A path is metered if and only if it is
// listed here, so the table is both the gate and the task label. Listing-only
// endpoints such as /v1/audio/voices, /props, /sdapi/v1/loras and
// /sdcpp/v1/capabilities are left out.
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

	// background jobs, followed by an async.Tracker
	videosPath:      hint.TaskVideoGeneration,
	sdcppVideosPath: hint.TaskVideoGeneration,
	sdcppImagesPath: hint.TaskImageGeneration,

	"/v1/audio/speech":         hint.TaskSpeech,
	"/v1/audio/transcriptions": hint.TaskTranscription,

	"/v1/systemone":          hint.TaskDecision,
	"/audioapi/v1/tasks/run": hint.TaskAudio,

	// a websocket, recorded once per session when it closes
	"/v1/realtime": hint.TaskRealtime,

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

// New constructs the selected local router, peer router, and HTTP handlers
// using the supplied configuration and shared services.
//
// code serves llama-swap's own source over MCP. It is built once by the caller
// and shared across reloads, so its checkout is fetched once per process; nil
// leaves the code__* tools out.
//
// New starts no models. Call StartPreload once this server is the only one
// running, so a reload never has two servers loading models.
func New(cfg config.Config, logs *logmon.Group, perfCtl *perf.Controller, st store.Store, build BuildInfo, hardware *hw.HardwareSnapshot, refs *docagent.Docs, code *sourcecode.Provider) (*Server, error) {
	authHooks, err := auth.NewHooks(cfg.EffectiveAuth(), logs.ProxyLogs)
	if err != nil {
		return nil, fmt.Errorf("building auth hooks: %w", err)
	}
	grantHooks, err := auth.NewGrantHooks(cfg.Grants)
	if err != nil {
		return nil, fmt.Errorf("building grant hooks: %w", err)
	}

	var local router.LocalRouter

	switch cfg.Routing.Router.Use {
	case "capacity":
		local, err = router.NewCapacity(cfg, logs)
		if err != nil {
			return nil, fmt.Errorf("creating capacity router: %w", err)
		}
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

	locks := lock.New(st.KeyValue())
	local.SetStartGate(locks.Check)

	shutdownCtx, shutdownFn := context.WithCancel(context.Background())
	s := &Server{
		cfg:           cfg,
		authHooks:     authHooks,
		grantHooks:    grantHooks,
		uiSessions:    newUISessions(cfg.UI.Session),
		logs:          logs,
		inflight:      newInflightTracker(),
		metrics:       newMetricsMonitor(logs.ProxyLogs, cfg.MetricsMaxInMemory, cfg.CaptureBuffer, st),
		store:         st,
		build:         build,
		hardware:      hardware,
		reference:     refs,
		activeProfile: cfg.Hooks.OnStartup.Profile,
		locks:         locks,
		local:         local,
		peer:          peer,
		tasks:         async.NewTracker(logs.ProxyLogs),
		shutdownCtx:   shutdownCtx,
		shutdownFn:    shutdownFn,
	}
	// a nil *perf.Controller must stay a nil interface
	if perfCtl != nil {
		s.perf = perfCtl
	}
	s.capcompat = capcompat.New(st.Cache(), logs.ProxyLogs)
	peer.StartCatalog(st.Cache(), func(peerID string) {
		event.Emit(swaputil.PeerCatalogChangedEvent{PeerID: peerID})
	})
	s.capcompatCancel = event.On(s.onUpstreamDetected)

	// SysProvider is constructed here because this is where perf and hardware
	// are in scope; wiring those in later is a change to internal/mcptools.
	providers := []mcptools.Provider{
		docagent.NewDocsProvider(refs),
		mcptools.NewSysProvider(nil),
		config.NewConfigProvider(cfg),
	}
	if code != nil {
		providers = append(providers, code)
	}
	tools, err := mcptools.New(providers...)
	if err != nil {
		return nil, fmt.Errorf("building the MCP tool registry: %w", err)
	}
	s.tools = tools

	s.routes()
	return s, nil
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

	// Configured voices are answered here, before route, so they need the
	// grant route would check; a local model's ID is its own. Without it
	// route answers the 403.
	if canUseModel(r, data.ModelID) && s.serveConfiguredVoices(w, r, data.ModelID) {
		return
	}

	s.route(w, r, data.ModelID)
}

// route sends r to the local or peer router that serves modelID, if the
// request was granted grant.Model for it and the model is not locked. Every
// client request for a model reaches a router through here, so this is the one
// place those checks are made; modelID must be final, with aliases, selectors
// and profiles applied. The grant comes first, so a refused client learns
// nothing about locks. The router's start gate covers a lock that lands after
// the check. Startup preload calls the local router directly: it is internal
// and has no auth.Identity.
func (s *Server) route(w http.ResponseWriter, r *http.Request, modelID string) {
	s.routeVia(w, r, modelID, s.serveLocal)
}

// routePassthrough is route for /upstream, /comfyui and /audiocpp, which
// reach the local router through serveLocalPassthrough.
func (s *Server) routePassthrough(w http.ResponseWriter, r *http.Request, modelID string) {
	s.routeVia(w, r, modelID, s.serveLocalPassthrough)
}

// serveLocal dispatches a request to the local router. Only routeVia may lead
// here: it checks the grant and the lock.
func (s *Server) serveLocal(w http.ResponseWriter, r *http.Request) {
	s.local.ServeHTTP(w, r)
}

func (s *Server) routeVia(w http.ResponseWriter, r *http.Request, modelID string, serveLocal http.HandlerFunc) {
	local := s.local.Handles(modelID)
	peer := !local && s.peer.Handles(modelID)

	// A peer model can be asked for by its short name; check the grant
	// against the fully qualified name it routes to, so the answer doesn't
	// depend on which name the client used.
	granted := modelID
	if peer {
		if peerID, peerModel, ok := s.cfg.ResolvePeerModel(modelID); ok {
			granted = config.PeerModelFQN(peerID, peerModel)
		}
	}
	if !canUseModel(r, granted) {
		s.logs.ProxyLogs.Infof("forbidden: %s %s: model %s not granted", r.Method, r.URL.Path, granted)
		swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: model not allowed: "+granted)
		return
	}

	switch {
	case local:
		if err := s.locks.Check(modelID); err != nil {
			if errors.Is(err, swaputil.ErrLocksUnreadable) {
				s.logs.ProxyLogs.Errorf("refusing request for model %s: %v", modelID, err)
			}
			swaputil.SendError(w, r, err)
			return
		}
		s.logs.ProxyLogs.Debugf("dispatch: using local process for model: %s", modelID)
		serveLocal(w, r)
	case peer:
		s.logs.ProxyLogs.Debugf("dispatch: using peer for model: %s", granted)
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

// rewriteQueryModel applies useModelName to the "model" query parameter before
// the request is forwarded upstream (#1490). The model comes from the request
// context so aliases, profiles and selectors resolve as they do for routing.
func rewriteQueryModel(cfg config.Config, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if data, err := swaputil.FetchContext(r, cfg); err == nil {
			if name := cfg.Models[data.ModelID].UseModelName; name != "" {
				r.URL.RawQuery = replaceQueryValue(r.URL.RawQuery, "model", name)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// replaceQueryValue sets every key pair in a raw query to value, leaving the
// other pairs byte-for-byte unchanged.
func replaceQueryValue(rawQuery, key, value string) string {
	pairs := strings.Split(rawQuery, "&")
	for i, pair := range pairs {
		k, _, _ := strings.Cut(pair, "=")
		if uk, err := url.QueryUnescape(k); err == nil && uk == key {
			pairs[i] = k + "=" + url.QueryEscape(value)
		}
	}
	return strings.Join(pairs, "&")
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
	r.URL.Path = strings.TrimPrefix(r.URL.Path, "/audioapi")
}

// routes builds the mux, registers every route, and wraps the mux with the
// global CORS middleware.
func (s *Server) routes() {

	modelMWs := []chain.Middleware{createContentTypeMiddleware(s.cfg.MaxRequestBodyBytes())}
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

	mux := http.NewServeMux()
	rt := newRouteTable(mux, CreateAuthMiddleware(s.authHooks, s.grantHooks, s.uiSessions, s.logs.ProxyLogs), s.logs.ProxyLogs)
	dispatch := http.HandlerFunc(s.localPeerHandler)

	for _, path := range modelPostJSONRoutes {
		rt.handle("POST "+path, grant.Inference, modelChain.Then(dispatch))
	}
	for _, path := range modelPostFormRoutes {
		rt.handle("POST "+path, grant.Inference, modelChain.Then(dispatch))
	}
	for _, path := range modelGetRoutes {
		h := modelChain.Then(dispatch)
		switch path {
		case "/v1/realtime":
			// Realtime transcription clients name the model in a
			// session.update event rather than the URL; see realtime_defer.go.
			h = deferRealtimeModel(h)
		case "/v1/audio/voices":
			h = modelChain.Then(rewriteQueryModel(s.cfg, dispatch))
		case "/props":
			// autoload=false must not start the model; see props.go.
			h = modelChain.ThenFunc(s.handleProps)
		}
		rt.handle("GET "+path, grant.Inference, h)
	}
	rt.handle("POST "+sdcppImagesPath, grant.Inference, modelChain.ThenFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleGenerationCreate(sdcppJobs, w, r)
	}))
	for _, api := range generationAPIs {
		job := func(w http.ResponseWriter, r *http.Request) { s.handleGenerationJob(api, w, r) }
		rt.handle("POST "+api.createPath, grant.Inference, modelChain.ThenFunc(func(w http.ResponseWriter, r *http.Request) {
			s.handleGenerationCreate(api, w, r)
		}))
		rt.handleFunc("GET "+api.jobsPath+"/{id}", grant.Inference, job)
		rt.handleFunc(api.cancelMethod+" "+api.jobsPath+"/{id}"+api.cancelSuffix, grant.Inference, job)
		if !api.inlineResult {
			rt.handleFunc("GET "+api.jobsPath+"/{id}/content", grant.Inference, job)
		}
	}

	rt.handleFunc("GET /v1/models", grant.Inference, s.handleListModels)
	rt.handleFunc("GET /models", grant.Inference, s.handleListModels)

	rt.publicFunc("GET /health", handleHealth)
	rt.publicFunc("GET /wol-health", handleHealth)
	rt.publicFunc("GET /{$}", handleRootRedirect)

	// Embedded UI. ServeMux's built-in /ui -> /ui/ redirect uses an absolute
	// Location, which would drop a prefix-stripping reverse proxy's path
	// prefix; this exact-match route keeps it relative instead (308 preserves
	// the method).
	rt.publicFunc("/ui", func(w http.ResponseWriter, r *http.Request) {
		redirectRelative(w, "ui/", http.StatusPermanentRedirect)
	})
	rt.publicFunc("GET /ui/", s.handleUI)
	rt.handleGuarded(uiSessionPath, grant.Operator, s.uiSessions.handler)
	rt.publicFunc("GET /favicon.ico", s.handleFavicon)

	rt.handleFunc("GET /logs", grant.Operator, s.handleLogs)
	rt.handleFunc("GET /logs/stream", grant.Operator, s.handleLogStream)
	rt.handleFunc("GET /logs/stream/{logMonitorID...}", grant.Operator, s.handleLogStream)
	rt.handleFunc("GET /metrics", grant.Operator, s.handleMetrics)
	rt.handleFunc("GET /unload", grant.Operator, s.handleUnload)
	rt.handleFunc("GET /running", grant.Operator, s.handleRunning)

	// Upstream passthrough. Meter only the model-dispatched endpoints that can
	// produce token usage/timings.
	upstreamChain := chain.New(
		CreateProfileMiddleware(s),
		CreateUpstreamInflightMiddleware(s.inflight, s.cfg),
		CreateMetricsMiddleware(s.metrics, s.cfg),
	)
	rt.publicFunc("GET /upstream", handleUpstreamRedirect)
	rt.handle("/upstream/{upstreamPath...}", grant.Upstream, upstreamChain.ThenFunc(s.handleUpstream))

	// ComfyUI compatibility passthrough. This uses the fixed comfyui_auto model,
	// whose compatibility settings are applied while loading config. A GET to
	// /ws may not start an unloaded model.
	rt.handleFunc("/comfyui", grant.Upstream, handleComfyUIRedirect)
	rt.handleFunc("/comfyui/{comfyPath...}", grant.Upstream, s.handleComfyUI)

	// audio.cpp UI passthrough. This uses the fixed audiocpp_auto model so
	// requests do not have to name a model.
	rt.handleFunc("/audiocpp", grant.Upstream, handleAudioCppRedirect)
	rt.handleFunc("/audiocpp/{audioCppPath...}", grant.Upstream, s.handleAudioCpp)

	// API consumed by the UI.
	rt.handleFunc("POST /api/models/unload", grant.Operator, s.handleAPIUnloadAll)
	rt.handleFunc("POST /api/models/unload/{model...}", grant.Operator, s.handleAPIUnloadModel)
	rt.handleFunc("POST /api/models/pause", grant.Operator, s.handleAPIPause)
	rt.handleFunc("POST /api/models/pause/{model...}", grant.Operator, s.handleAPIPause)
	rt.handleFunc("POST /api/models/resume", grant.Operator, s.handleAPIResume)
	rt.handleFunc("POST /api/models/resume/{model...}", grant.Operator, s.handleAPIResume)
	rt.handleFunc("GET /api/profiles", grant.Operator, s.handleAPIProfiles)
	rt.handleFunc("PUT /api/profiles/active", grant.Operator, s.handleAPIActiveProfile)
	rt.handleFunc("POST /api/inflight/{id}/cancel", grant.Operator, s.handleAPICancelInflight)
	rt.handleFunc("GET /api/events", grant.Operator, s.handleAPIEvents)
	rt.handleFunc("GET /api/events/logs", grant.Operator, s.handleAPILogEvents)
	rt.handleFunc("GET /api/metrics/activity", grant.Operator, s.handleAPIActivity)
	rt.handleFunc("GET /api/metrics/stats", grant.Operator, s.handleAPIActivityStats)
	rt.handleFunc("GET /api/metrics/overview", grant.Operator, s.handleAPIActivityOverview)
	rt.handleFunc("GET /api/metrics/diagnostics", grant.Operator, s.handleAPIActivityDiagnostics)
	rt.handleFunc("GET /api/performance", grant.Operator, s.handleAPIPerformance)
	rt.handleFunc("GET /api/version", grant.Operator, s.handleAPIVersion)
	rt.handleFunc("GET /api/hardware", grant.Operator, s.handleAPIHardware)
	rt.handleFunc("GET /api/tailcat", grant.Operator, s.handleAPITailcat)
	rt.handleFunc("GET /api/peers", grant.Operator, s.handleAPIPeers)
	rt.handleFunc("POST /api/peers/{peer}/refresh", grant.Operator, s.handleAPIRefreshPeer)
	rt.handleFunc("GET /api/captures/{id}", grant.Operator, s.handleAPICapture)
	rt.handleFunc("DELETE /api/captures/{id}", grant.Operator, s.handleAPIDeleteCapture)

	// Stateless MCP server exposing llama-swap's own documentation as tools,
	// consumed by the Playground's agentic chat and by any external MCP client.
	// Registered without a method so non-POST reaches the handler and gets a
	// 405 with Allow, rather than the mux's bare 404.
	if !s.cfg.HelpAgent.Disable {
		rt.handleFunc("/api/mcp", grant.Operator, s.handleAPIMCP)
	}

	s.routeAccess = rt.access
	s.mux = mux
	s.handler = chain.New(CreateRequestLogMiddleware(s.logs.HttpLogs), CreateCORSMiddleware(s.cfg)).Then(mux)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// ServeTailcatHTTP applies Tailcat's deliberately narrow HTTP capability
// surface before delegating to the normal, API-key-protected handler.
func (s *Server) ServeTailcatHTTP(w http.ResponseWriter, r *http.Request) {
	tc := s.cfg.Tailcat
	if !s.cfg.TailcatEnabled() || tc == nil {
		http.NotFound(w, r)
		return
	}
	// tailcat.allow is enforced per request rather than by the Tailcat
	// listener so config reloads can change it without restarting the
	// listener, and so removed keys lose access on kept-alive connections.
	if !tailcatClientAllowed(tc.Allow, r) {
		http.Error(w, "Tailcat client not allowed", http.StatusForbidden)
		return
	}

	inference := isTailcatInferenceRequest(r)
	if !tc.Admin {
		allowed := r.Method == http.MethodGet && (r.URL.Path == "/health" || r.URL.Path == "/v1/models" || r.URL.Path == "/models")
		if r.Method == http.MethodOptions {
			allowed = isTailcatInferencePath(r.URL.Path)
		}
		if inference {
			allowed = true
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
	}

	// Requests about a generation job do not name a model; see handleGenerationJob.
	if (inference || isGenerationCreate(r)) && r.Method != http.MethodOptions {
		// Normalize first so the model lookup sees the same body format the
		// model chain will. A body over the size cap gets a 413 so the client
		// knows to send less; other body errors look like an unknown model.
		if bodyErr := prepareModelBody(w, r, s.cfg.MaxRequestBodyBytes()); bodyErr != nil {
			if bodyErr.status == http.StatusRequestEntityTooLarge {
				swaputil.SendResponse(w, r, bodyErr.status, bodyErr.message)
				return
			}
			http.NotFound(w, r)
			return
		}
		model, err := swaputil.ExtractModel(r)
		if bodyErr := bodyTooLargeFrom(err); bodyErr != nil {
			swaputil.SendResponse(w, r, bodyErr.status, bodyErr.message)
			return
		}
		if err != nil || !tailcatModelAllowed(tc.Models, model) {
			http.NotFound(w, r)
			return
		}
	}
	r = r.WithContext(context.WithValue(r.Context(), tailcatRequestContextKey{}, true))
	s.handler.ServeHTTP(w, r)
}

// tailcatClientAllowed reports whether the request's authenticated Tailcat
// node key is in allow. Access is denied by default: an empty allow list
// permits no client, and "*" permits every client.
func tailcatClientAllowed(allow []string, r *http.Request) bool {
	if slices.Contains(allow, config.TailcatAllowAll) {
		return true
	}
	nodeKey, ok := tailcat.NodeKeyFromContext(r.Context())
	return ok && slices.Contains(allow, nodeKey)
}

func isTailcatInferenceRequest(r *http.Request) bool {
	if r.Method == http.MethodPost {
		for _, path := range modelPostJSONRoutes {
			if r.URL.Path == path {
				return true
			}
		}
		for _, path := range modelPostFormRoutes {
			if r.URL.Path == path {
				return true
			}
		}
	}
	if r.Method == http.MethodGet {
		for _, path := range modelGetRoutes {
			if r.URL.Path == path {
				return true
			}
		}
	}
	return false
}

func isTailcatInferencePath(path string) bool {
	for _, candidate := range modelPostJSONRoutes {
		if path == candidate {
			return true
		}
	}
	for _, candidate := range modelPostFormRoutes {
		if path == candidate {
			return true
		}
	}
	for _, candidate := range modelGetRoutes {
		if path == candidate {
			return true
		}
	}
	return false
}

func tailcatModelAllowed(models []string, id string) bool {
	for _, exposed := range models {
		if exposed == "*" || exposed == id {
			return true
		}
	}
	return false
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
	if s.capcompatCancel != nil {
		s.capcompatCancel()
	}

	if s.tasks != nil {
		s.tasks.Close()
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error

	// Server.Shutdown is a closed list: anything holding resources that is not
	// released here leaks. The tool registry is cheap today and expensive once
	// a provider holds upstream connections or subprocesses.
	if err := s.tools.Shutdown(timeout); err != nil {
		errs = append(errs, err)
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

	// Stop the capture prune goroutine before the caller closes the store.
	// A request still finishing can store a capture after this; its prune
	// request is dropped and the next server's pruner catches up.
	if s.metrics != nil {
		if err := s.metrics.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
