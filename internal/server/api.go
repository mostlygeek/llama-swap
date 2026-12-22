package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// modelRecord is one entry in the OpenAI-compatible /v1/models listing.
type modelRecord struct {
	ID                  string         `json:"id"`
	Object              string         `json:"object"`
	Created             int64          `json:"created"`
	OwnedBy             string         `json:"owned_by"`
	Name                string         `json:"name,omitempty"`
	Description         string         `json:"description,omitempty"`
	Architecture        map[string]any `json:"architecture,omitempty"`
	Capabilities        map[string]any `json:"capabilities,omitempty"`
	SupportedParameters []string       `json:"supported_parameters,omitempty"`
	ContextLength       int            `json:"context_length,omitempty"`
	ContextWindow       int            `json:"context_window,omitempty"`
	MaxInputTokens      int            `json:"max_input_tokens,omitempty"`
	MaxOutputTokens     int            `json:"max_output_tokens,omitempty"`
	ReasoningSupported  bool           `json:"reasoning_supported,omitempty"`
	ReasoningDefault    string         `json:"reasoning_default,omitempty"`
	ReasoningEfforts    []string       `json:"reasoning_efforts,omitempty"`
	ReasoningBudgets    map[string]int `json:"reasoning_budgets,omitempty"`
	Meta                map[string]any `json:"meta,omitempty"`
	Status              map[string]any `json:"status"`
}

// cappedMetadataKeys are top-level /v1/models fields produced by the
// capabilities renderer. If a model's metadata block defines any of these
// keys, the renderer's values win and the metadata keys are dropped.
var cappedMetadataKeys = map[string]struct{}{
	"architecture":         {},
	"capabilities":         {},
	"supported_parameters": {},
	"context_length":       {},
	"context_window":       {},
	"max_input_tokens":     {},
	"max_output_tokens":    {},
	"reasoning_supported":  {},
	"reasoning_default":    {},
	"reasoning_efforts":    {},
	"reasoning_budgets":    {},
}

// renderCapabilities converts a model's capabilities config into additional
// /v1/models fields. Returns zero values when caps.Empty() is true.
func renderCapabilities(caps config.ModelCapConfig) (arch map[string]any, capsMap map[string]any, params []string, ctxLen, maxInputTokens, maxOutputTokens int, reasoningSupported bool, reasoningDefault string, reasoningEfforts []string, reasoningBudgets map[string]int) {
	if caps.Empty() {
		return
	}

	hasIn := len(caps.In) > 0
	hasOut := len(caps.Out) > 0

	if hasIn || hasOut {
		arch = make(map[string]any)
	}
	if hasIn {
		arch["input_modalities"] = caps.In
	}
	if hasOut {
		arch["output_modalities"] = caps.Out
	}
	if hasIn && hasOut {
		arch["modality"] = strings.Join(caps.In, "+") + "->" + strings.Join(caps.Out, "+")
	}

	// Build capabilities map only if there's something to put in it.
	if hasIn || hasOut || caps.Tools || caps.Reranker {
		capsMap = make(map[string]any)
	}

	if hasIn {
		if contains(caps.In, "image") {
			capsMap["vision"] = true
		}
		if contains(caps.In, "video") {
			capsMap["video_understanding"] = true
		}
	}
	if hasIn && hasOut {
		if contains(caps.In, "audio") && contains(caps.Out, "text") {
			capsMap["audio_transcriptions"] = true
		}
		if contains(caps.In, "text") && contains(caps.Out, "audio") {
			capsMap["audio_speech"] = true
		}
		if contains(caps.In, "text") && contains(caps.Out, "image") {
			capsMap["image_generation"] = true
		}
		if contains(caps.In, "image") && contains(caps.Out, "image") {
			capsMap["image_to_image"] = true
		}
		if contains(caps.In, "text") && contains(caps.Out, "video") {
			capsMap["video_generation"] = true
		}
		if contains(caps.In, "image") && contains(caps.Out, "video") {
			capsMap["image_to_video"] = true
		}
		if contains(caps.In, "video") && contains(caps.Out, "video") {
			capsMap["video_to_video"] = true
		}
	}

	if caps.Tools {
		capsMap["function_calling"] = true
		params = []string{"tools", "tool_choice"}
	}

	if caps.Reranker {
		capsMap["reranker"] = true
	}

	if caps.Context > 0 {
		ctxLen = caps.Context
	}
	if caps.MaxOutputTokens > 0 {
		maxOutputTokens = caps.MaxOutputTokens
		if caps.Context > 0 {
			maxInputTokens = caps.Context - caps.MaxOutputTokens
		}
	}
	if caps.Reasoning.Enabled() {
		reasoningSupported = true
		reasoningDefault = caps.Reasoning.Default
		reasoningEfforts = make([]string, 0, len(caps.Reasoning.Efforts))
		reasoningBudgets = make(map[string]int, len(caps.Reasoning.Efforts))
		for effort, budget := range caps.Reasoning.Efforts {
			reasoningEfforts = append(reasoningEfforts, effort)
			reasoningBudgets[effort] = budget
		}
		sort.Strings(reasoningEfforts)
		params = append(params, "reasoning_effort")
	}

	return
}

// contains reports whether s is present in ss.
func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// filterCappedMetadata returns metadata with renderer-owned keys removed.
func filterCappedMetadata(md map[string]any) map[string]any {
	if len(md) == 0 {
		return nil
	}
	filtered := make(map[string]any, len(md))
	for k, v := range md {
		if _, capped := cappedMetadataKeys[k]; !capped {
			filtered[k] = v
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// handleListModels serves the OpenAI-compatible model listing: local models
// (with optional aliases) plus peer models.
func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request) {
	created := time.Now().Unix()
	data := make([]modelRecord, 0, len(s.cfg.Models)+len(s.cfg.Selectors))
	running := s.local.RunningModels()
	modelIDs := make(map[string]struct{})

	modelStatus := func(id string) string {
		if _, ok := running[id]; ok {
			return "loaded"
		}
		return "unloaded"
	}

	newRecord := func(
		id, name, description string,
		metadata map[string]any,
		caps config.ModelCapConfig,
		status string,
		internalMetadata map[string]any,
	) modelRecord {
		rec := modelRecord{
			ID:          id,
			Object:      "model",
			Created:     created,
			OwnedBy:     "llama-swap",
			Name:        strings.TrimSpace(name),
			Description: strings.TrimSpace(description),
			Status:      map[string]any{"value": status},
		}
		rec.Architecture, rec.Capabilities, rec.SupportedParameters, rec.ContextLength, rec.MaxInputTokens, rec.MaxOutputTokens, rec.ReasoningSupported, rec.ReasoningDefault, rec.ReasoningEfforts, rec.ReasoningBudgets = renderCapabilities(caps)
		// context_window mirrors context_length for OpenAI-compatible gateways
		// (e.g. Bifrost) that read the context size from this field name.
		rec.ContextWindow = rec.ContextLength
		if !caps.Empty() {
			metadata = filterCappedMetadata(metadata)
		}
		llamaSwapMetadata := make(map[string]any, len(metadata)+len(internalMetadata))
		for key, value := range metadata {
			llamaSwapMetadata[key] = value
		}
		for key, value := range internalMetadata {
			llamaSwapMetadata[key] = value
		}
		if len(llamaSwapMetadata) > 0 || rec.ContextLength > 0 {
			rec.Meta = make(map[string]any)
			if len(llamaSwapMetadata) > 0 {
				rec.Meta["llamaswap"] = llamaSwapMetadata
			}
			if rec.ContextLength > 0 {
				rec.Meta["n_ctx"] = rec.ContextLength
			}
		}
		return rec
	}

	for id, mc := range s.cfg.Models {
		modelIDs[id] = struct{}{}
		for _, alias := range mc.Aliases {
			modelIDs[alias] = struct{}{}
		}

		if mc.Unlisted || mc.Disabled {
			continue
		}
		// A profile can pin the model and each alias to a different model,
		// so each name is checked on its own.
		listModel := s.modelNameGranted(r, id)
		var aliases []string
		if s.cfg.IncludeAliasesInList {
			for _, alias := range mc.Aliases {
				if alias := strings.TrimSpace(alias); alias != "" && s.modelNameGranted(r, alias) {
					aliases = append(aliases, alias)
				}
			}
		}
		if !listModel && len(aliases) == 0 {
			continue
		}
		status := modelStatus(id)
		internalMetadata := map[string]any{"type": "model"}
		if len(mc.Aliases) > 0 {
			internalMetadata["aliases"] = mc.Aliases
		}
		// Resolved once and reused for the aliases, which describe the same
		// upstream and must not disagree with the model they point at.
		caps := s.resolveCapabilities(r.Context(), id, mc)
		if listModel {
			data = append(data, newRecord(id, mc.Name, mc.Description, mc.Metadata, caps, status, internalMetadata))
		}

		for _, alias := range aliases {
			data = append(data, newRecord(
				alias,
				mc.Name,
				mc.Description,
				mc.Metadata,
				caps,
				status,
				map[string]any{"type": "alias", "modelID": id},
			))
		}
	}

	for peerID := range s.cfg.Peers {
		for _, modelID := range s.cfg.PeerModelIDs(peerID) {
			fqn := config.PeerModelFQN(peerID, modelID)
			modelIDs[fqn] = struct{}{}
			if resolvedPeer, resolvedModel, found := s.cfg.ResolvePeerModel(modelID); found &&
				resolvedPeer == peerID && resolvedModel == modelID {
				modelIDs[modelID] = struct{}{}
			}
			if !s.modelNameGranted(r, fqn) {
				continue
			}
			if record, ok := s.cfg.PeerModelRecord(peerID, modelID); ok {
				if rec, ok := peerCatalogRecord(fqn, peerID, modelID, record, created); ok {
					data = append(data, rec)
					continue
				}
			}
			data = append(data, newRecord(
				fqn,
				peerID+": "+modelID,
				"",
				nil,
				config.ModelCapConfig{},
				"unloaded",
				map[string]any{"type": "peer", "peerID": peerID},
			))
		}
	}

	for selectorID, selector := range s.cfg.Selectors {
		modelIDs[selectorID] = struct{}{}
		if selector.Unlisted || !s.modelNameGranted(r, selectorID) {
			continue
		}
		status := "unloaded"
		for _, target := range selector.Targets {
			modelID, local := s.cfg.RealModelName(target)
			if local {
				state := running[modelID]
				if state == process.StateReady || state == process.StateStarting {
					status = "loaded"
				}
			}
			if selector.Strategy == config.SelectorStrategyPin || status == "loaded" {
				break
			}
		}
		internalMetadata := map[string]any{
			"type":     "selector",
			"strategy": selector.Strategy,
			"targets":  selector.Targets,
		}
		if selector.Strategy == config.SelectorStrategySpillover {
			internalMetadata["spillover"] = selector.Settings.Spillover
		}
		data = append(data, newRecord(
			selectorID,
			selector.Name,
			selector.Description,
			selector.Metadata,
			config.ModelCapConfig{},
			status,
			internalMetadata,
		))
	}

	if profile, ok := s.cfg.Profiles[s.ActiveProfile()]; ok {
		for pin, target := range profile.Pins {
			if target == "" {
				continue
			}
			if _, shadowsModel := modelIDs[pin]; shadowsModel {
				continue
			}
			if !s.modelNameGranted(r, pin) {
				continue
			}
			data = append(data, newRecord(
				pin,
				"",
				"",
				nil,
				config.ModelCapConfig{},
				"unloaded",
				map[string]any{"type": "profile"},
			))
		}
	}

	sort.Slice(data, func(i, j int) bool { return data[i].ID < data[j].ID })
	// A Tailcat caller only sees the models the listener may serve.
	if isTailcatRequest(r.Context()) {
		exposed := s.cfg.Tailcat
		filtered := data[:0]
		if exposed != nil {
			for _, record := range data {
				if tailcatModelAllowed(exposed.Models, record.ID) {
					filtered = append(filtered, record)
				}
			}
		}
		data = filtered
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

// runningModel is one entry in the /running listing.
type runningModel struct {
	Model       string `json:"model"`
	State       string `json:"state"`
	Cmd         string `json:"cmd"`
	Proxy       string `json:"proxy"`
	TTL         int    `json:"ttl"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// handleUnload stops every running local process. Peer models are remote and
// unaffected.
func (s *Server) handleUnload(w http.ResponseWriter, r *http.Request) {
	s.local.Unload(0)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// handleRunning lists local processes that are not stopped, joining each model
// ID against its config for the cmd/proxy/ttl/name/description metadata.
func (s *Server) handleRunning(w http.ResponseWriter, r *http.Request) {
	states := s.local.RunningModels()
	list := make([]runningModel, 0, len(states))
	for id, state := range states {
		mc := s.cfg.Models[id]
		list = append(list, runningModel{
			Model:       id,
			State:       string(state),
			Cmd:         mc.Cmd,
			Proxy:       mc.Proxy,
			TTL:         mc.UnloadAfter,
			Name:        mc.Name,
			Description: mc.Description,
		})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Model < list[j].Model })

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"running": list})
}

// discardResponseWriter satisfies http.ResponseWriter for preload requests,
// dropping the body while capturing the status code.
type discardResponseWriter struct {
	header http.Header
	status int
}

func (d *discardResponseWriter) Header() http.Header {
	if d.header == nil {
		d.header = make(http.Header)
	}
	return d.header
}

func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

func (d *discardResponseWriter) WriteHeader(status int) {
	if swaputil.IsInformationalStatus(status) {
		return
	}
	d.status = status
}

// startPreload fires a background GET / at every model named in
// Hooks.OnStartup.Preload so they are warm before the first real request.
// Preload names are already resolved to real model IDs by config loading.
//
// The GET / only triggers the swap. Success is judged by whether the model's
// process reached StateReady, not by the upstream's response: many upstreams
// (llama-server built without its web UI, kokoro-fastapi, ...) answer "/"
// with 404 even though they are up and serving.
func (s *Server) startPreload() {
	models := s.cfg.Hooks.OnStartup.Preload
	if len(models) == 0 {
		return
	}
	s.preloadMu.Lock()
	if s.preloadStarted || s.shuttingDown.Load() || s.shutdownCtx.Err() != nil {
		s.preloadMu.Unlock()
		return
	}
	s.preloadStarted = true
	s.preloadWg.Add(1)
	s.preloadMu.Unlock()

	go func() {
		defer s.preloadWg.Done()
		for _, modelID := range models {
			if s.shutdownCtx.Err() != nil {
				return
			}
			if !s.local.Handles(modelID) {
				s.logs.ProxyLogs.Warnf("preload: model %s is not a local model, skipping", modelID)
				continue
			}
			if s.cfg.Models[modelID].Disabled {
				s.logs.ProxyLogs.Warnf("preload: model %s is disabled, skipping", modelID)
				continue
			}
			// A locked model must not be loaded (upstream #1521).
			if err := s.locks.Check(modelID); err != nil {
				s.logs.ProxyLogs.Warnf("preload: model %s is locked, skipping", modelID)
				continue
			}
			s.logs.ProxyLogs.Infof("preloading model: %s", modelID)

			status := s.warmModel(s.shutdownCtx, modelID, false)

			if s.shutdownCtx.Err() != nil {
				return
			}

			success := s.local.RunningModels()[modelID] == process.StateReady
			if !success {
				s.logs.ProxyLogs.Errorf("failed to preload model %s: not ready (status %d)", modelID, status)
			}
			event.Emit(swaputil.ModelPreloadedEvent{ModelName: modelID, Success: success})
		}
	}()
}

// warmModel loads modelID by sending a background GET / through the local
// router, the way a client request would, and returns the HTTP status the
// request ended with. noEvict makes the scheduler refuse (409) instead of
// stopping another model. The upstream's own answer to GET / counts too, so a
// server without a root route reports 404 after loading fine. Cancelling ctx
// abandons the request; a load it already started still completes.
func (s *Server) warmModel(ctx context.Context, modelID string, noEvict bool) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	if err != nil {
		return http.StatusInternalServerError
	}
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{
		Model: modelID, ModelID: modelID, NoEvict: noEvict, Metadata: make(map[string]string),
	}))

	dw := &discardResponseWriter{status: http.StatusOK}
	s.local.ServeHTTP(dw, req)
	return dw.status
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

func handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui", http.StatusFound)
}

func handleUpstreamRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/ui/models", http.StatusFound)
}

// handleUpstream proxies ANY request under /upstream/<model>/<path> directly to
// the model's process, bypassing model dispatch by body/query inspection.
func (s *Server) handleUpstream(w http.ResponseWriter, r *http.Request) {
	upstreamPath := r.PathValue("upstreamPath")

	searchName, modelID, remainingPath, found := swaputil.FindModelInPath(s.cfg, "/"+upstreamPath)
	if !found {
		swaputil.SendResponse(w, r, http.StatusNotFound, "model not found")
		return
	}

	// Grant first, then locks: a refused client learns nothing about pause
	// state (upstream routeVia semantics, applied to the passthrough for
	// upstream #1521).
	granted := modelID
	if !s.local.Handles(modelID) {
		if peerID, peerModel, ok := s.cfg.ResolvePeerModel(modelID); ok {
			granted = config.PeerModelFQN(peerID, peerModel)
		}
	}
	if !canUseModel(r, granted) {
		s.logs.ProxyLogs.Infof("forbidden: %s %s: model %s not granted", r.Method, r.URL.Path, granted)
		swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: model not allowed: "+granted)
		return
	}
	if s.local.Handles(modelID) {
		if err := s.locks.Check(modelID); err != nil {
			swaputil.SendError(w, r, err)
			return
		}
	}

	// Redirect /upstream/model to /upstream/model/ so relative URLs in upstream
	// responses resolve. 301 for GET/HEAD, 308 otherwise to preserve the method.
	if remainingPath == "/" && !strings.HasSuffix(r.URL.Path, "/") {
		newPath := "/upstream/" + searchName + "/"
		if r.URL.RawQuery != "" {
			newPath += "?" + r.URL.RawQuery
		}
		// #nosec G710 -- relative same-origin redirect (fixed "/upstream/" prefix
		// + resolved model name); the host is never user-controlled.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			http.Redirect(w, r, newPath, http.StatusMovedPermanently) // nosemgrep: go.lang.security.injection.open-redirect.open-redirect
		} else {
			http.Redirect(w, r, newPath, http.StatusPermanentRedirect) // nosemgrep: go.lang.security.injection.open-redirect.open-redirect
		}
		return
	}

	// Strip the /upstream/<model> prefix before forwarding. URL.Path is decoded,
	// so retain the matching escaped suffix in RawPath for the reverse proxy.
	escapedRemaining := swaputil.EscapedPathSuffix(r.URL.EscapedPath(), "/upstream/"+searchName)
	r.URL.Path = remainingPath
	r.URL.RawPath = escapedRemaining
	// Pin the resolved model so the router skips body/query extraction.
	*r = *r.WithContext(swaputil.SetContext(r.Context(), swaputil.ReqContextData{Model: searchName, ModelID: modelID, Metadata: make(map[string]string)}))

	// If the path matches an upstream.ignorePaths entry and the model is
	// not already loaded, refuse the request without triggering a swap. The
	// server was not able to process the response because the model was not
	// already loaded.
	for _, re := range s.cfg.Upstream.IgnorePaths {
		if !re.MatchString(remainingPath) {
			continue
		}
		if s.local.Handles(modelID) {
			state, ok := s.local.RunningModels()[modelID]
			if !ok || state != process.StateReady {
				swaputil.SendResponse(w, r, http.StatusConflict,
					fmt.Sprintf("model %s is not loaded; path matches upstream.ignorePaths", modelID))
				return
			}
		}
		// Either the model is already loaded (no swap would be triggered)
		// or this is a peer model (peer proxying never swaps). Fall through
		// to normal dispatch.
		break
	}

	switch {
	case s.local.Handles(modelID):
		s.serveLocalPassthrough(w, r)
	case s.peer.Handles(modelID):
		s.peer.ServeHTTP(w, r)
	default:
		swaputil.SendResponse(w, r, http.StatusNotFound, "no router for model "+modelID)
	}
}

// peerCatalogRecord adapts a discovered peer catalog entry into a
// /v1/models record. The peer's own entry supplies name, description,
// context length, capabilities and metadata; meta.llamaswap is rewritten to
// describe the model as this instance's peer model. ok is false if the
// record cannot be read as a model entry. (Fork note: upstream's version
// also normalizes reasoning shapes that this fork's modelRecord does not
// carry.)
func peerCatalogRecord(fqn, peerID, modelID string, record map[string]any, created int64) (modelRecord, bool) {
	raw, err := json.Marshal(record)
	if err != nil {
		return modelRecord{}, false
	}
	var rec modelRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return modelRecord{}, false
	}

	rec.ID = fqn
	rec.Object = "model"
	if rec.Created == 0 {
		rec.Created = created
	}
	if rec.OwnedBy == "" {
		rec.OwnedBy = "llama-swap"
	}
	name := strings.TrimSpace(rec.Name)
	if name == "" {
		name = modelID
	}
	rec.Name = peerID + ": " + name
	if rec.ContextWindow == 0 {
		rec.ContextWindow = rec.ContextLength
	}
	// The peer's status is a stale snapshot from its last catalog fetch.
	rec.Status = nil

	// Keep the peer's custom metadata but drop fields that describe the
	// model in the peer's own namespace.
	llamaSwap := map[string]any{}
	if peerMeta, ok := rec.Meta["llamaswap"].(map[string]any); ok {
		for key, value := range peerMeta {
			switch key {
			case "type", "modelID", "peerID", "strategy":
				continue
			}
			llamaSwap[key] = value
		}
	}
	llamaSwap["type"] = "peer"
	llamaSwap["peerID"] = peerID
	if rec.Meta == nil {
		rec.Meta = make(map[string]any)
	}
	rec.Meta["llamaswap"] = llamaSwap
	return rec, true
}

// modelNameGranted reports whether the request may use name: the active
// profile's pin applied, then a selector's, an alias's model, a peer model's
// fully qualified name. A pin selector always picks its first target; any
// other selector counts when any of its targets does.
func (s *Server) modelNameGranted(r *http.Request, name string) bool {
	if profile, ok := s.cfg.Profiles[s.ActiveProfile()]; ok {
		if target := profile.Pins[name]; target != "" {
			name = target
		}
	}
	if selector, ok := s.cfg.Selectors[name]; ok {
		targets := selector.Targets
		if selector.Strategy == config.SelectorStrategyPin && len(targets) > 0 {
			targets = targets[:1]
		}
		for _, target := range targets {
			if canUseModel(r, s.grantedModelID(target)) {
				return true
			}
		}
		return false
	}
	return canUseModel(r, s.grantedModelID(name))
}

// grantedModelID maps a listing name to the ID the grant check sees: a local
// model's real ID or a peer model's fully qualified name.
func (s *Server) grantedModelID(name string) string {
	if real, ok := s.cfg.RealModelName(name); ok {
		return real
	}
	if peerID, peerModel, ok := s.cfg.ResolvePeerModel(name); ok {
		return config.PeerModelFQN(peerID, peerModel)
	}
	return name
}
