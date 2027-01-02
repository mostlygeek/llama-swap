package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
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
	// Modalities mirrors the architecture block /v1/models reports, shaped to
	// the UI's Model.modalities so the SSE feed and the OpenAI listing agree.
	// Nil for peers and models without declared or discovered modalities.
	Modalities *apiModalities `json:"modalities,omitempty"`
}

type apiModalities struct {
	In  []string `json:"in,omitempty"`
	Out []string `json:"out,omitempty"`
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
	json.NewEncoder(w).Encode(map[string]any{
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
	json.NewEncoder(w).Encode(map[string]any{"active": nullableProfile(s.ActiveProfile())})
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
		}
		// Same resolution /v1/models uses, so the dashboard and the OpenAI
		// listing never disagree about what a model can do. Bound by
		// shutdownCtx rather than a request: modelStatus is also called from
		// event callbacks that have no request of their own.
		caps := s.resolveCapabilities(s.shutdownCtx, id, mc)
		arch, capsMap, _, ctxLen := renderCapabilities(caps)
		var modalities *apiModalities
		if in, ok := arch["input_modalities"].([]string); ok {
			modalities = &apiModalities{In: in}
		}
		if out, ok := arch["output_modalities"].([]string); ok {
			if modalities == nil {
				modalities = &apiModalities{}
			}
			modalities.Out = out
		}
		models = append(models, apiModel{
			Id:              id,
			Name:            mc.Name,
			Description:     mc.Description,
			State:           state,
			Unlisted:        mc.Unlisted,
			Aliases:         mc.Aliases,
			Capabilities:    capsMap,
			Modalities:      modalities,
			ContextLength:   ctxLen,
			ReadySince:      readySince,
			UptimeMs:        uptimeMs,
			LoadingProgress: loading.Progress,
			LoadingMessage:  loading.Message,
		})
	}

	for peerID := range s.cfg.Peers {
		for _, modelID := range s.cfg.PeerModelIDs(peerID) {
			m := apiModel{Id: config.PeerModelFQN(peerID, modelID), PeerID: peerID}
			if record, ok := s.cfg.PeerModelRecord(peerID, modelID); ok {
				m.Name, _ = record["name"].(string)
				m.Description, _ = record["description"].(string)
				if n, ok := record["context_length"].(float64); ok {
					m.ContextLength = int(n)
				}
			}
			models = append(models, m)
		}
	}

	return models
}

// handleAPIUnloadAll stops every running local process.
func (s *Server) handleAPIUnloadAll(w http.ResponseWriter, r *http.Request) {
	s.local.Unload(0)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
}

// handleAPIUnloadModel stops a single named local process.
func (s *Server) handleAPIUnloadModel(w http.ResponseWriter, r *http.Request) {
	realName, ok := s.localModelFromPath(w, r)
	if !ok {
		return
	}
	s.local.Unload(0, realName)
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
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
	s.metrics.overlayCaptureState(page.Data)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(page)
}

// handleAPIActivityStats serves aggregate activity statistics and histograms.
func (s *Server) handleAPIActivityStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.Activity().Stats(r.Context(), store.ActivityStatsQuery{
		Model: strings.TrimSpace(r.URL.Query().Get("model")),
	})
	if err != nil {
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to get activity stats")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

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
	return store.ActivityFilter{Start: end.Add(-span), End: end, BucketZone: zone, ModelScope: r.URL.Query()["model"], Tasks: r.URL.Query()["task"]}, bucket, nil
}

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
	json.NewEncoder(w).Encode(overview)
}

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
	json.NewEncoder(w).Encode(diagnostics)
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

func parseActivityQuery(r *http.Request) (store.ActivityQuery, error) {
	const defaultLimit = 25
	query := store.ActivityQuery{
		Limit: defaultLimit,
		Page:  1,
	}
	query.SrcPrefix = r.URL.Query().Get("src_prefix")
	query.ModelScope = r.URL.Query()["model_scope"]
	query.Tasks = r.URL.Query()["task"]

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
		if !store.ValidActivitySortKey(raw) {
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
	json.NewEncoder(w).Encode(map[string]string{
		"version":    s.build.Version,
		"commit":     s.build.Commit,
		"build_date": s.build.Date,
	})
}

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
	json.NewEncoder(w).Encode(map[string]any{"enabled": enabled, "address": address, "models": models})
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

// handleAPIHardware serves the hardware snapshot captured at process startup.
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

// handleAPICapture returns the stored request/response capture for the
// capture ID recorded on an activity row.
func (s *Server) handleAPICapture(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !store.ValidCaptureID(id) {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	capture := s.metrics.getCaptureByID(id)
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
	w.Write(jsonBytes)
}

// handleAPIDeleteCapture deletes a capture by ID. It is idempotent: deleting
// a capture that was already pruned or deleted still returns 204.
func (s *Server) handleAPIDeleteCapture(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !store.ValidCaptureID(id) {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid capture ID")
		return
	}

	enabled, err := s.metrics.deleteCaptureByID(id)
	if err != nil {
		s.logs.ProxyLogs.Warnf("failed to delete capture %s: %v", id, err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to delete capture")
		return
	}
	if !enabled {
		swaputil.SendResponse(w, r, http.StatusNotFound, "captures are disabled")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAPICancelInflight cancels an active model-dispatched request or
// background job by its inflight ID. Normal cleanup removes the row and emits
// the update.
func (s *Server) handleAPICancelInflight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if jobID, ok := s.inflight.JobID(id); ok {
		if task, ok := s.tasks.Lookup(jobID); ok {
			if err := task.Cancel(r.Context()); err != nil {
				swaputil.SendResponse(w, r, http.StatusBadGateway, fmt.Sprintf("cancelling job %s: %v", jobID, err))
				return
			}
		}
	} else if !s.inflight.Cancel(id) {
		swaputil.SendResponse(w, r, http.StatusNotFound, "inflight request not found")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"msg": "ok"})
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
// function that unsubscribes. A non-nil modelChanges requests the model
// listing at startup and whenever a change is signalled.
func (s *Server) serveSSE(w http.ResponseWriter, r *http.Request, name string, modelChanges <-chan struct{}, setup func(send func(messageEnvelope)) (unsubscribe func())) {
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
	resync := make(chan struct{}, 1)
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

	// Full snapshots and activity refreshes can supersede a pending
	// update of the same type. The UI reads activity from the store.
	var pendingMu sync.Mutex
	pending := make(map[messageType]messageEnvelope)
	send := func(msg messageEnvelope) {
		switch msg.Type {
		case msgTypeModelStatus, msgTypePause, msgTypeProfile, msgTypeUIConfig, msgTypeActivity:
			pendingMu.Lock()
			defer pendingMu.Unlock()
			if _, waiting := pending[msg.Type]; !waiting {
				select {
				case sendBuffer <- msg:
					return
				default:
				}
			}
			pending[msg.Type] = msg
			return
		}
		select {
		case sendBuffer <- msg:
		case <-ctx.Done():
			if n, ok := cancelled.Add(); ok {
				reportCancelled(n)
			}
		default:
			// A lost remove may be the last update for this request.
			if msg.Type == msgTypeInFlight {
				select {
				case resync <- struct{}{}:
				default:
				}
			}
			if n, ok := dropped.Add(); ok {
				reportDropped(n)
			}
		}
	}

	// Rejoin the tail so stale queued values cannot overtake a newer one.
	refill := func() {
		pendingMu.Lock()
		defer pendingMu.Unlock()
		for kind, msg := range pending {
			select {
			case sendBuffer <- msg:
				delete(pending, kind)
			default:
				return
			}
		}
	}

	write := func(msg messageEnvelope) {
		data, err := json.Marshal(msg)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "event:message\ndata:%s\n\n", data)
		flusher.Flush()
	}
	writeModels := func() {
		if data, err := json.Marshal(s.modelStatus()); err == nil {
			write(messageEnvelope{Type: msgTypeModelStatus, Data: string(data)})
		}
	}

	defer setup(send)()
	if modelChanges != nil {
		writeModels()
	}
	var stale int
	for {
		var msg messageEnvelope
		select {
		case <-ctx.Done():
			return
		case <-s.shutdownCtx.Done():
			return
		case <-modelChanges:
			writeModels()
			continue
		case <-resync:
			// The snapshot supersedes only in-flight messages already queued.
			// Preserve other events and any new updates arriving after this point.
			stale = len(sendBuffer)
			data, err := json.Marshal(s.inflight.Current())
			if err != nil {
				continue
			}
			msg = messageEnvelope{Type: msgTypeInFlight, Data: string(data)}
		case msg = <-sendBuffer:
			refill()
			if stale > 0 {
				stale--
				if msg.Type == msgTypeInFlight {
					continue
				}
			}
		}
		write(msg)
	}
}

// handleAPIEvents streams server events (model status, activity, in-flight
// requests, UI config, profile and pause changes) to the client as Server-Sent
// Events. Log data has its own stream, handleAPILogEvents.
func (s *Server) handleAPIEvents(w http.ResponseWriter, r *http.Request) {
	// The model list is a full snapshot. While a client is catching up,
	// queue a single refresh and read current state when it can write again.
	modelChanges := make(chan struct{}, 1)
	s.serveSSE(w, r, "handleAPIEvents", modelChanges, func(send func(messageEnvelope)) func() {
		// Events arrive on their own goroutines, alongside the initial payload.
		// Reading a state and queueing it under one lock keeps an older
		// snapshot from being queued after a newer one.
		var snapshotMu sync.Mutex

		sendModels := func() {
			select {
			case modelChanges <- struct{}{}:
			default:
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
			// The UI hides its Help page when the help agent is disabled.
			uiConfig := struct {
				config.UIConfig
				HelpAgent config.HelpAgentConfig `json:"helpagent"`
			}{s.cfg.UI, s.cfg.HelpAgent}
			if j, err := json.Marshal(uiConfig); err == nil {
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
			event.On(func(e swaputil.ModelCapabilitiesChangedEvent) { sendModels() }),
			event.On(func(e swaputil.ConfigFileChangedEvent) { sendModels() }),
			event.On(func(e swaputil.PeerCatalogChangedEvent) { sendModels() }),
			event.On(func(e swaputil.ProfileChangedEvent) {
				sendProfile()
				sendModels()
			}),
			event.On(func(e ActivityLogEvent) { sendActivity(e.Metrics.ID) }),
			event.On(func(e swaputil.InFlightRequestsEvent) { sendInFlight(e) }),
			event.On(func(e swaputil.InferencePausedEvent) { sendPause() }),
		}

		// initial payload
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

	s.serveSSE(w, r, "handleAPILogEvents", nil, func(send func(messageEnvelope)) func() {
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

// apiPeer is a configured peer as reported by /api/peers.
type apiPeer struct {
	ID      string                    `json:"id"`
	Models  int                       `json:"models"`
	Catalog *router.PeerCatalogStatus `json:"catalog,omitempty"`
}

// peerStatus returns each configured peer, how many models it provides and,
// for peers with a catalog, the state of model discovery, sorted by ID.
func (s *Server) peerStatus() []apiPeer {
	statuses := make(map[string]router.PeerCatalogStatus)
	for _, status := range s.peer.CatalogStatus() {
		statuses[status.PeerID] = status
	}

	peers := make([]apiPeer, 0, len(s.cfg.Peers))
	for peerID := range s.cfg.Peers {
		p := apiPeer{ID: peerID, Models: len(s.cfg.PeerModelIDs(peerID))}
		if status, ok := statuses[peerID]; ok {
			p.Catalog = &status
		}
		peers = append(peers, p)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].ID < peers[j].ID })
	return peers
}

// handleAPIPeers reports each configured peer, how many models it provides
// and, for peers with a catalog, the state of model discovery.
func (s *Server) handleAPIPeers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.peerStatus())
}

// handleAPIRefreshPeer fetches a peer's model catalog now and responds with
// the peer's updated status. Peers without model discovery are a no-op. A
// failed fetch keeps the last model list and responds 502 with the error.
func (s *Server) handleAPIRefreshPeer(w http.ResponseWriter, r *http.Request) {
	peerID := r.PathValue("peer")
	if _, err := s.peer.RefreshCatalog(r.Context(), peerID); err != nil {
		if errors.Is(err, router.ErrPeerNotFound) {
			swaputil.SendResponse(w, r, http.StatusNotFound, "peer not found: "+peerID)
			return
		}
		swaputil.SendResponse(w, r, http.StatusBadGateway, "refreshing peer "+peerID+": "+err.Error())
		return
	}
	for _, p := range s.peerStatus() {
		if p.ID == peerID {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(p)
			return
		}
	}
	swaputil.SendResponse(w, r, http.StatusNotFound, "peer not found: "+peerID)
}
