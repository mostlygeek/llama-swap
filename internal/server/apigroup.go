package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/store"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// apiModel is one entry in the /api/events modelStatus payload.
type apiModel struct {
	Id            string         `json:"id"`
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	State         string         `json:"state"`
	Unlisted      bool           `json:"unlisted"`
	Disabled      bool           `json:"disabled"`
	PeerID        string         `json:"peerID"`
	Aliases       []string       `json:"aliases,omitempty"`
	Capabilities  map[string]any `json:"capabilities,omitempty"`
	ContextLength int            `json:"context_length,omitempty"`
	// ReadySince is when the model last became ready (RFC 3339). Only set
	// while the model is ready.
	ReadySince string `json:"readySince,omitempty"`
	// UptimeMs is how long the model has been ready as of this payload. The
	// UI counts from it rather than from ReadySince, so a browser clock that
	// differs from the server's doesn't skew the uptime.
	UptimeMs int64 `json:"uptimeMs,omitempty"`
	// LoadingProgress is the fraction loaded (0 to 1) the upstream last
	// reported through its health check. Only set while the model is starting
	// and its upstream reports progress.
	LoadingProgress *float64 `json:"loadingProgress,omitempty"`
	// LoadingMessage is the loading step the upstream last reported. Only set
	// while the model is starting.
	LoadingMessage string `json:"loadingMessage,omitempty"`
}

type apiProfile struct {
	ID          string            `json:"id"`
	Description string            `json:"description"`
	Pins        map[string]string `json:"pins"`
}

func nullableProfile(name string) any {
	if name == "" {
		return nil
	}
	return name
}

func (s *Server) handleAPIProfiles(w http.ResponseWriter, r *http.Request) {
	ids := make([]string, 0, len(s.cfg.Profiles))
	for id := range s.cfg.Profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	profiles := make([]apiProfile, 0, len(ids))
	for _, id := range ids {
		profile := s.cfg.Profiles[id]
		profiles = append(profiles, apiProfile{
			ID:          id,
			Description: profile.Description,
			Pins:        profile.Pins,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"active":   nullableProfile(s.ActiveProfile()),
		"profiles": profiles,
	})
}

func (s *Server) handleAPIActiveProfile(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid profile request")
		return
	}
	raw, ok := body["name"]
	if !ok {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "profile name is required")
		return
	}

	var name string
	if string(raw) != "null" {
		if err := json.Unmarshal(raw, &name); err != nil {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "profile name must be a string or null")
			return
		}
	}
	if _, err := s.setActiveProfile(name); err != nil {
		swaputil.SendResponse(w, r, http.StatusNotFound, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"active": nullableProfile(s.ActiveProfile())})
}

// modelStatus returns every configured model joined with its current process
// state (defaulting to "stopped"), followed by peer models.
func (s *Server) modelStatus() []apiModel {
	running := s.local.RunningStatus()

	ids := make([]string, 0, len(s.cfg.Models))
	for id := range s.cfg.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	models := make([]apiModel, 0, len(ids))
	for _, id := range ids {
		mc := s.cfg.Models[id]
		state := "stopped"
		var readySince string
		var uptimeMs int64
		var loading process.LoadingProgress
		if st, ok := running[id]; ok {
			state = string(st.State)
			if st.State == process.StateReady && !st.ReadySince.IsZero() {
				readySince = st.ReadySince.UTC().Format(time.RFC3339)
				// At least 1 so omitempty keeps it for a model that just became ready.
				uptimeMs = max(1, time.Since(st.ReadySince).Milliseconds())
			}
			if st.State == process.StateStarting && st.Loading != nil {
				loading = *st.Loading
			}
		} else if mc.Disabled {
			// A disabled model never starts, so its process state is not in
			// the running snapshot; report the configured state (PR #738).
			state = "disabled"
		}
		// Same resolution /v1/models uses, so the dashboard and the OpenAI
		// listing never disagree about what a model can do. Bound by
		// shutdownCtx rather than a request: modelStatus is also called from
		// event callbacks that have no request of their own.
		caps := s.resolveCapabilities(s.shutdownCtx, id, mc)
		_, capsMap, _, ctxLen, _, _, _, _, _, _ := renderCapabilities(caps)
		models = append(models, apiModel{
			Id:              id,
			Name:            mc.Name,
			Description:     mc.Description,
			State:           state,
			Unlisted:        mc.Unlisted,
			Disabled:        mc.Disabled,
			Aliases:         mc.Aliases,
			Capabilities:    capsMap,
			ContextLength:   ctxLen,
			ReadySince:      readySince,
			UptimeMs:        uptimeMs,
			LoadingProgress: loading.Progress,
			LoadingMessage:  loading.Message,
		})
	}

	for peerID := range s.cfg.Peers {
		for _, modelID := range s.cfg.PeerModelIDs(peerID) {
			models = append(models, apiModel{Id: config.PeerModelFQN(peerID, modelID), PeerID: peerID})
		}
	}

	return models
}

// handleAPIUnloadAll stops every running local process.
func (s *Server) handleAPIUnloadAll(w http.ResponseWriter, r *http.Request) {
	s.local.Unload(0)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
}

// handleAPIUnloadModel stops a single named local process.
func (s *Server) handleAPIUnloadModel(w http.ResponseWriter, r *http.Request) {
	requested := strings.TrimPrefix(r.PathValue("model"), "/")
	if status, message := s.unloadLocalModel(requested); status != 0 {
		swaputil.SendResponse(w, r, status, message)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// unloadLocalModel resolves a configured model or alias and stops only its
// canonical local process. It returns an HTTP status and message on failure.
func (s *Server) unloadLocalModel(requested string) (int, string) {
	realName, found := s.cfg.RealModelName(requested)
	if !found {
		return http.StatusNotFound, "model not found"
	}
	if s.cfg.Models[realName].Disabled {
		return http.StatusForbidden, "model is disabled"
	}
	if !s.local.Handles(realName) {
		return http.StatusNotFound, "no local server found for requested model"
	}
	s.local.Unload(0, realName)
	return 0, ""
}

// handleOpenWebUIUnload provides llama.cpp's named-model unload endpoint for
// Open WebUI while keeping llama-swap's management API unchanged.
func (s *Server) handleOpenWebUIUnload(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string `json:"model"`
	}
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid unload request")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid unload request")
		return
	}

	if strings.TrimSpace(body.Model) == "" {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "model is required")
		return
	}
	if status, message := s.unloadLocalModel(body.Model); status != 0 {
		swaputil.SendResponse(w, r, status, message)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"status": true})
}

// handleAPIActivity serves paginated activity table rows.
func (s *Server) handleAPIActivity(w http.ResponseWriter, r *http.Request) {
	query, err := parseActivityQuery(r)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.store.Activity().List(r.Context(), query)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get activity")
		return
	}
	s.metrics.overlayCaptureState(r.Context(), page.Data)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

// handleAPIActivityStats serves aggregate activity statistics and histograms
// plus the server's pricing snapshot, which the UI uses to estimate token
// costs for the same rows.
func (s *Server) handleAPIActivityStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.Activity().Stats(r.Context(), store.ActivityStatsQuery{
		Model: strings.TrimSpace(r.URL.Query().Get("model")),
	})
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get activity stats")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		store.ActivityStats
		Pricing APIPricing `json:"pricing"`
	}{ActivityStats: stats, Pricing: s.apiPricing()})
}

func parseActivityLimit(raw string) (int, error) {
	limit, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid limit")
	}
	if limit > 0 && limit < 1000 {
		return limit, nil
	}
	return 0, fmt.Errorf("limit must be between 1 and 999")
}

// parseActivityTime reads an optional RFC3339 timestamp param, matching the
// ?after= convention used by handleAPIPerformance. A missing param is the zero
// time, which the store treats as unbounded. The UI does not send these; they
// exist for direct API consumers.
func parseActivityTime(r *http.Request, param string) (time.Time, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid '%s' timestamp, use RFC3339 format", param)
	}
	return parsed, nil
}

// parseActivityID reads an optional row id bound. A missing param is 0, which
// the store treats as unbounded.
func parseActivityID(r *http.Request, param string) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(param))
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.Atoi(raw)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("%s must be >= 1", param)
	}
	return id, nil
}

// activityGraphWindow reads the ?window= and ?timezone= params shared by the
// overview and diagnostics graph endpoints. The window fixes both the time
// span and the bucket width the store groups by.
func activityGraphWindow(r *http.Request) (store.ActivityFilter, time.Duration, error) {
	var span, bucket time.Duration
	switch r.URL.Query().Get("window") {
	case "1h":
		span, bucket = time.Hour, 5*time.Minute
	case "12h":
		span, bucket = 12*time.Hour, 30*time.Minute
	case "24h":
		span, bucket = 24*time.Hour, time.Hour
	case "", "7d":
		span, bucket = 7*24*time.Hour, 3*time.Hour
	case "30d":
		span, bucket = 30*24*time.Hour, 24*time.Hour
	default:
		return store.ActivityFilter{}, 0, fmt.Errorf("window must be 1h, 12h, 24h, 7d, or 30d")
	}

	zone := time.UTC
	if name := r.URL.Query().Get("timezone"); name != "" {
		var err error
		zone, err = time.LoadLocation(name)
		if err != nil || name == "Local" {
			return store.ActivityFilter{}, 0, fmt.Errorf("invalid timezone")
		}
	}
	end := time.Now().Truncate(time.Second)
	return store.ActivityFilter{Start: end.Add(-span), End: end, BucketZone: zone, ModelScope: r.URL.Query()["model"]}, bucket, nil
}

// handleAPIActivityOverview serves the graph buckets: per-model request and
// token totals grouped by the window's bucket width.
func (s *Server) handleAPIActivityOverview(w http.ResponseWriter, r *http.Request) {
	filter, bucket, err := activityGraphWindow(r)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, err.Error())
		return
	}
	overview, err := s.store.Activity().Overview(r.Context(), filter, bucket)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get activity overview")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(overview)
}

// handleAPIActivityDiagnostics serves the per-model performance and reporting
// coverage summary for the same window.
func (s *Server) handleAPIActivityDiagnostics(w http.ResponseWriter, r *http.Request) {
	filter, bucket, err := activityGraphWindow(r)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, err.Error())
		return
	}
	diagnostics, err := s.store.Activity().Diagnostics(r.Context(), filter, bucket)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get activity diagnostics")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(diagnostics)
}

func parseActivityQuery(r *http.Request) (store.ActivityQuery, error) {
	const defaultLimit = 25
	query := store.ActivityQuery{
		Limit: defaultLimit,
		Page:  1,
	}
	query.SrcPrefix = r.URL.Query().Get("src_prefix")

	// model repeats to filter on several models at once (?model=a&model=b).
	// A single ?model=x stays a plain exact match.
	for _, raw := range r.URL.Query()["model"] {
		if model := strings.TrimSpace(raw); model != "" {
			query.Models = append(query.Models, model)
		}
	}

	start, err := parseActivityTime(r, "start")
	if err != nil {
		return store.ActivityQuery{}, err
	}
	end, err := parseActivityTime(r, "end")
	if err != nil {
		return store.ActivityQuery{}, err
	}
	if !start.IsZero() && !end.IsZero() && start.After(end) {
		return store.ActivityQuery{}, fmt.Errorf("start must be before end")
	}
	query.Start, query.End = start, end

	minID, err := parseActivityID(r, "min_id")
	if err != nil {
		return store.ActivityQuery{}, err
	}
	maxID, err := parseActivityID(r, "max_id")
	if err != nil {
		return store.ActivityQuery{}, err
	}
	if minID > 0 && maxID > 0 && minID > maxID {
		return store.ActivityQuery{}, fmt.Errorf("min_id must be <= max_id")
	}
	query.MinID, query.MaxID = minID, maxID

	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		limit, err := parseActivityLimit(raw)
		if err != nil {
			return store.ActivityQuery{}, err
		}
		query.Limit = limit
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			return store.ActivityQuery{}, fmt.Errorf("page must be >= 1")
		}
		query.Page = page
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("sort")); raw != "" {
		if _, ok := store.ActivitySortColumn(raw); !ok {
			return store.ActivityQuery{}, fmt.Errorf("invalid sort column")
		}
		query.Sort = raw
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("order")); raw != "" {
		switch strings.ToLower(raw) {
		case "asc", "desc":
			query.Order = strings.ToLower(raw)
		default:
			return store.ActivityQuery{}, fmt.Errorf("order must be asc or desc")
		}
	}

	return query, nil
}

// handleAPIVersion serves the build metadata.
func (s *Server) handleAPIVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"version":    s.build.Version,
		"commit":     s.build.Commit,
		"build_date": s.build.Date,
	})
}

// handleAPIHardware serves the hardware snapshot captured at process startup.
func (s *Server) handleAPITailcat(w http.ResponseWriter, r *http.Request) {
	address := ""
	models := []string{}
	enabled := s.cfg.TailcatEnabled()
	if enabled {
		address = s.TailcatAddress()
		if ids := s.tailcatExposedModelIDs(); ids != nil {
			models = ids
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"enabled": enabled, "address": address, "models": models}); err != nil {
		s.logs.ProxyLogs.Warnf("failed to encode tailcat status: %v", err)
	}
}

// tailcatExposedModelIDs returns the sorted model IDs a Tailcat caller can
// currently request, using the same active-profile routing rules as the
// listener itself (ServeTailcatHTTP's tailcatModelAllowed check): local
// models and their aliases, selectors, the active profile's pins, and peer
// models addressed either by their fully qualified name or, where
// unambiguous, their bare name. A "*" entry expands to every candidate.
func (s *Server) tailcatExposedModelIDs() []string {
	tc := s.cfg.Tailcat
	if tc == nil {
		return nil
	}

	candidates := make(map[string]struct{})
	for id, mc := range s.cfg.Models {
		// A disabled model must not be advertised as requestable (PR #738).
		if mc.Disabled {
			continue
		}
		candidates[id] = struct{}{}
		for _, alias := range mc.Aliases {
			candidates[alias] = struct{}{}
		}
	}
	for selectorID := range s.cfg.Selectors {
		candidates[selectorID] = struct{}{}
	}
	for peerID := range s.cfg.Peers {
		for _, modelID := range s.cfg.PeerModelIDs(peerID) {
			candidates[config.PeerModelFQN(peerID, modelID)] = struct{}{}
			if resolvedPeer, resolvedModel, found := s.cfg.ResolvePeerModel(modelID); found &&
				resolvedPeer == peerID && resolvedModel == modelID {
				candidates[modelID] = struct{}{}
			}
		}
	}
	if profile, ok := s.cfg.Profiles[s.ActiveProfile()]; ok {
		for pin, target := range profile.Pins {
			if target != "" {
				candidates[pin] = struct{}{}
			}
		}
	}

	ids := make([]string, 0, len(candidates))
	for id := range candidates {
		if tailcatModelAllowed(tc.Models, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) handleAPIHardware(w http.ResponseWriter, r *http.Request) {
	if s.hardware == nil {
		swaputil.SendResponse(w, r, http.StatusServiceUnavailable, "hardware detection unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(s.hardware); err != nil {
		s.logs.ProxyLogs.Warnf("failed to encode hardware snapshot: %v", err)
	}
}

// activityCaptureID resolves the capture ID recorded on an activity row. The
// UI addresses captures by their activity row ID, which stays stable across
// the store port.
func (s *Server) activityCaptureID(ctx context.Context, activityID int) (string, error) {
	entry, found, err := s.store.Activity().Get(ctx, activityID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return entry.CaptureID, nil
}

// handleAPICapture returns the stored request/response capture for an
// activity row. The capture lives in the store's captures database; it can
// be gone when pruning removed it.
func (s *Server) handleAPICapture(w http.ResponseWriter, r *http.Request) {
	activityID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	captureID, err := s.activityCaptureID(r.Context(), activityID)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to read activity")
		return
	}
	if captureID == "" {
		swaputil.SendResponse(w, r, http.StatusNotFound, "capture not found")
		return
	}

	capture := s.metrics.getCaptureByID(r.Context(), captureID)
	if capture == nil {
		swaputil.SendResponse(w, r, http.StatusNotFound, "capture not found")
		return
	}

	jsonBytes, err := json.Marshal(capture)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to marshal capture")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(jsonBytes) // nosemgrep: go.lang.security.audit.xss.no-direct-write-to-responsewriter.no-direct-write-to-responsewriter
}

// handleAPICapturePin flags an activity row's capture to survive pruning.
// Captures are persisted in the store's captures database already, so pinning
// only toggles the flag. The capture must still exist.
func (s *Server) handleAPICapturePin(w http.ResponseWriter, r *http.Request) {
	activityID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	captureID, err := s.activityCaptureID(r.Context(), activityID)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to read activity")
		return
	}
	if captureID == "" {
		swaputil.SendResponse(w, r, http.StatusNotFound, "capture not found")
		return
	}

	if err := s.store.Captures().Pin(r.Context(), captureID); err != nil {
		s.logs.ProxyLogs.Warnf("failed to pin capture %s: %v", captureID, err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to pin capture")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
}

// handleAPICaptureUnpin clears an activity row's capture pin flag.
// Unpinning an unpinned capture is a no-op.
func (s *Server) handleAPICaptureUnpin(w http.ResponseWriter, r *http.Request) {
	activityID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	captureID, err := s.activityCaptureID(r.Context(), activityID)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to read activity")
		return
	}
	if captureID == "" {
		swaputil.SendResponse(w, r, http.StatusNotFound, "capture not found")
		return
	}

	if err := s.store.Captures().Unpin(r.Context(), captureID); err != nil {
		s.logs.ProxyLogs.Warnf("failed to unpin capture %s: %v", captureID, err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to unpin capture")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
}

// handleAPICancelInflight cancels an active model-dispatched request by its
// inflight ID. Normal request cleanup removes the row and emits the update.
func (s *Server) handleAPICancelInflight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || !s.inflight.Cancel(id) {
		swaputil.SendResponse(w, r, http.StatusNotFound, "inflight request not found")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
}

type messageType string

const (
	msgTypeModelStatus messageType = "modelStatus"
	msgTypeLogData     messageType = "logData"
	msgTypeActivity    messageType = "activity"
	msgTypeInFlight    messageType = "inflight"
	msgTypeUIConfig    messageType = "uiConfig"
	msgTypeProfile     messageType = "profileChanged"
	msgTypePause       messageType = "pauseChanged"
)

// sendDropReportInterval is how often an SSE handler reports messages that
// were dropped because the send buffer was full.
const sendDropReportInterval = 5 * time.Second

type messageEnvelope struct {
	Type messageType `json:"type"`
	Data string      `json:"data"`
}

// serveSSE streams messages to the client as Server-Sent Events until the
// client disconnects or the server shuts down. setup subscribes to the events
// the stream carries, queues any initial payload with send, and returns a
// function that unsubscribes. name identifies the handler in drop warnings.
func (s *Server) serveSSE(w http.ResponseWriter, r *http.Request, name string, setup func(send func(messageEnvelope)) (unsubscribe func())) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// prevent nginx from buffering SSE
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	// internal/event already has a 50K event buffer
	// a 1K message buffer should be enough, watch the logs for the warning that the sendBuffer is full
	sendBuffer := make(chan messageEnvelope, 1024)
	ctx, cancel := uiSessionStreamContext(r)
	defer cancel()

	// Dropped messages are counted and reported at most once per interval.
	// Logging every drop floods the logs because each warning becomes a log
	// event that may be sent over this same buffer, which drops again.
	dropped := newSuppressionCounter(sendDropReportInterval)
	cancelled := newSuppressionCounter(sendDropReportInterval)
	reportDropped := func(n int) {
		s.logs.ProxyLogs.Warnf("%s sendBuffer full, %d messages suppressed", name, n)
	}
	reportCancelled := func(n int) {
		s.logs.ProxyLogs.Warnf("%s send suppressed due to context done, %d messages suppressed", name, n)
	}
	// runs after setup's subscriptions are removed so any remaining counts
	// are reported before the connection goes away
	defer func() {
		if n, ok := dropped.Flush(); ok {
			reportDropped(n)
		}
		if n, ok := cancelled.Flush(); ok {
			reportCancelled(n)
		}
	}()

	send := func(msg messageEnvelope) {
		select {
		case sendBuffer <- msg:
		case <-ctx.Done():
			if n, ok := cancelled.Add(); ok {
				reportCancelled(n)
			}
		default:
			if n, ok := dropped.Add(); ok {
				reportDropped(n)
			}
		}
	}

	defer setup(send)()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCtx.Done():
			return
		case msg := <-sendBuffer:
			data, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event:message\ndata:%s\n\n", data) // nosemgrep: go.lang.security.audit.xss.no-fprintf-to-responsewriter.no-fprintf-to-responsewriter
			flusher.Flush()
		}
	}
}

// handleAPIEvents streams server events (model status, activity, in-flight
// requests, UI config, profile changes) to the client as Server-Sent Events.
// Log data has its own stream, handleAPILogEvents.
func (s *Server) handleAPIEvents(w http.ResponseWriter, r *http.Request) {
	s.serveSSE(w, r, "handleAPIEvents", func(send func(messageEnvelope)) func() {
		// Events arrive on their own goroutines, alongside the initial payload.
		// Reading a state and queueing it under one lock keeps an older
		// snapshot from being queued after a newer one (upstream #1506-era
		// ordering, applied to the pause stream too).
		var snapshotMu sync.Mutex

		sendModels := func() {
			if data, err := json.Marshal(s.modelStatus()); err == nil {
				send(messageEnvelope{Type: msgTypeModelStatus, Data: string(data)})
			}
		}
		sendActivity := func(id int) {
			if j, err := json.Marshal(map[string]int{"id": id}); err == nil {
				send(messageEnvelope{Type: msgTypeActivity, Data: string(j)})
			}
		}
		sendInFlight := func(update swaputil.InFlightRequestsEvent) {
			if update.Operation == inflightOperationSnapshot && update.Requests == nil {
				update.Requests = []swaputil.InflightRequestEntry{}
			}
			if j, err := json.Marshal(update); err == nil {
				send(messageEnvelope{Type: msgTypeInFlight, Data: string(j)})
			}
		}
		sendUIConfig := func() {
			snapshotMu.Lock()
			defer snapshotMu.Unlock()
			if j, err := json.Marshal(s.cfg.UI); err == nil {
				send(messageEnvelope{Type: msgTypeUIConfig, Data: string(j)})
			}
		}
		sendProfile := func() {
			snapshotMu.Lock()
			defer snapshotMu.Unlock()
			if j, err := json.Marshal(map[string]any{"active": nullableProfile(s.ActiveProfile())}); err == nil {
				send(messageEnvelope{Type: msgTypeProfile, Data: string(j)})
			}
		}

		sendPause := func() {
			snapshotMu.Lock()
			defer snapshotMu.Unlock()
			locks, err := s.locks.Snapshot()
			if err != nil {
				s.logs.ProxyLogs.Errorf("sending pause state: %v", err)
				return
			}
			if j, err := json.Marshal(locks); err == nil {
				send(messageEnvelope{Type: msgTypePause, Data: string(j)})
			}
		}

		unsubscribe := []context.CancelFunc{
			event.On(func(e swaputil.ProcessStateChangeEvent) { sendModels() }),
			event.On(func(e swaputil.ProcessLoadingEvent) { sendModels() }),
			event.On(func(e swaputil.InferencePausedEvent) { sendPause() }),
			event.On(func(e swaputil.ModelCapabilitiesChangedEvent) { sendModels() }),
			event.On(func(e swaputil.ConfigFileChangedEvent) { sendModels() }),
			event.On(func(e swaputil.ProfileChangedEvent) {
				sendProfile()
				sendModels()
			}),
			event.On(func(e ActivityLogEvent) { sendActivity(e.Metrics.ID) }),
			event.On(func(e swaputil.InFlightRequestsEvent) { sendInFlight(e) }),
		}

		// initial payload
		sendModels()
		sendUIConfig()
		sendProfile()
		sendPause()
		sendInFlight(s.inflight.Current())

		return func() { cancelAll(unsubscribe) }
	})
}

// handleAPILogEvents streams log data to the client as Server-Sent Events.
// The streams are chosen with repeated query parameters, for example
// ?stream=proxy&stream=http. Each stream's history is sent first unless
// ?no-history is set.
func (s *Server) handleAPILogEvents(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	names := query["stream"]
	if len(names) == 0 {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "at least one stream is required: proxy, upstream or http")
		return
	}
	streams := make(map[logmon.StreamID]*logmon.Monitor, len(names))
	for _, name := range names {
		id := logmon.StreamID(name)
		log, ok := s.logs.Stream(id)
		if !ok {
			swaputil.SendResponse(w, r, http.StatusBadRequest, fmt.Sprintf("invalid stream %q. Use proxy, upstream or http", name))
			return
		}
		streams[id] = log
	}
	_, skipHistory := query["no-history"]

	s.serveSSE(w, r, "handleAPILogEvents", func(send func(messageEnvelope)) func() {
		sendLogData := func(source logmon.StreamID, data []byte) {
			if j, err := json.Marshal(map[string]string{"source": string(source), "data": string(data)}); err == nil {
				send(messageEnvelope{Type: msgTypeLogData, Data: string(j)})
			}
		}

		unsubscribe := make([]context.CancelFunc, 0, len(streams))
		for id, log := range streams {
			unsubscribe = append(unsubscribe, log.OnLogData(func(data []byte) { sendLogData(id, data) }))
		}
		if !skipHistory {
			for id, log := range streams {
				if history := log.GetHistory(); len(history) != 0 {
					sendLogData(id, history)
				}
			}
		}
		return func() { cancelAll(unsubscribe) }
	})
}

// cancelAll calls every cancel function, last first, matching the order
// deferred calls would run in.
func cancelAll(cancels []context.CancelFunc) {
	for i := len(cancels) - 1; i >= 0; i-- {
		cancels[i]()
	}
}

// localModelFromPath returns the real ID of the local model named by the
// route's {model...} wildcard. It writes a 404 when it returns false.
func (s *Server) localModelFromPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	realName, found := s.cfg.RealModelName(strings.TrimPrefix(r.PathValue("model"), "/"))
	if !found {
		swaputil.SendResponse(w, r, http.StatusNotFound, "model not found")
		return "", false
	}
	if !s.local.Handles(realName) {
		swaputil.SendResponse(w, r, http.StatusNotFound, "no local server found for requested model")
		return "", false
	}
	return realName, true
}

// handleAPIToolStats serves the aggregated tool call statistics (issue #30):
// totals plus ranked by-tool, by-source and top-target lists. Optional
// ?model= filters on the exact model, ?limit= bounds each list (1-100,
// default 20), ?after=/?before= bound the window (RFC3339).
func (s *Server) handleAPIToolStats(w http.ResponseWriter, r *http.Request) {
	query := store.ToolCallQuery{Model: strings.TrimSpace(r.URL.Query().Get("model"))}

	for param, dest := range map[string]*time.Time{
		"after":  &query.After,
		"before": &query.Before,
	} {
		raw := strings.TrimSpace(r.URL.Query().Get(param))
		if raw == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			swaputil.SendResponse(w, r, http.StatusBadRequest, fmt.Sprintf("invalid '%s' timestamp, use RFC3339 format", param))
			return
		}
		*dest = parsed
	}

	limit := 20
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 100 {
			swaputil.SendResponse(w, r, http.StatusBadRequest, "limit must be between 1 and 100")
			return
		}
		limit = parsed
	}

	stats, err := s.store.ToolCalls().Stats(r.Context(), query, limit)
	if err != nil {
		s.logs.ProxyLogs.Warnf("failed to aggregate tool stats: %v", err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get tool stats")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(stats)
}

// handleAPIDeleteCapture deletes the capture recorded on an activity row.
// Fork note: like GET and pin/unpin, {id} is the activity row ID, matching
// the UI's addressing (upstream addresses the capture ID directly). It is
// idempotent: deleting a capture that was already pruned or deleted still
// returns 204.
func (s *Server) handleAPIDeleteCapture(w http.ResponseWriter, r *http.Request) {
	activityID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	captureID, err := s.activityCaptureID(r.Context(), activityID)
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to read activity")
		return
	}
	if captureID == "" {
		swaputil.SendResponse(w, r, http.StatusNotFound, "capture not found")
		return
	}

	enabled, err := s.metrics.deleteCaptureByID(captureID)
	if err != nil {
		s.logs.ProxyLogs.Warnf("failed to delete capture %s: %v", captureID, err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to delete capture")
		return
	}
	if !enabled {
		// 503, not the 404 an already-pruned capture gets: the UI treats 404
		// as success there, and a disabled captures config must surface as a
		// failure (fork divergence from upstream #1431, which sends 404).
		swaputil.SendResponse(w, r, http.StatusServiceUnavailable, "captures are disabled")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
