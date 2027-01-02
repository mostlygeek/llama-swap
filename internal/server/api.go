package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// modelRecord is one entry in the OpenAI-compatible /v1/models listing.
type modelRecord struct {
	ID                  string                 `json:"id"`
	Object              string                 `json:"object"`
	Created             int64                  `json:"created"`
	OwnedBy             string                 `json:"owned_by"`
	Name                string                 `json:"name,omitempty"`
	Description         string                 `json:"description,omitempty"`
	Architecture        map[string]any         `json:"architecture,omitempty"`
	Capabilities        map[string]any         `json:"capabilities,omitempty"`
	SupportedParameters []string               `json:"supported_parameters,omitempty"`
	ContextLength       int                    `json:"context_length,omitempty"`
	ContextWindow       int                    `json:"context_window,omitempty"`
	Reasoning           *modelReasoning        `json:"reasoning,omitempty"`
	ReasoningOptions    []modelReasoningOption `json:"reasoning_options,omitempty"`
	Tags                []string               `json:"tags,omitempty"`
	Meta                map[string]any         `json:"meta,omitempty"`
	// Status is the lifecycle state of a process llama-swap manages. Peer
	// models have none, so it is omitted for them.
	Status map[string]any `json:"status,omitempty"`
}

// modelReasoning is OpenRouter's top-level reasoning block. Its field names
// are the ones OpenRouter clients read from /v1/models.
type modelReasoning struct {
	Mandatory        bool     `json:"mandatory"`
	SupportedEfforts []string `json:"supported_efforts,omitempty"`
}

// modelReasoningOption is one Vercel AI Gateway reasoning control. Only
// effort controls are emitted, and only when the upstream reports levels.
type modelReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
}

// renderCapabilities converts a model's capabilities config into additional
// /v1/models fields. Returns zero values when caps.Empty() is true.
func renderCapabilities(caps config.ModelCapConfig) (arch map[string]any, capsMap map[string]any, params []string, ctxLen int) {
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
	if hasIn || hasOut || caps.Tools || caps.Reranker || caps.Embeddings || caps.SupportsReasoning() {
		capsMap = make(map[string]any)
	}

	if hasIn {
		if contains(caps.In, "image") {
			capsMap["vision"] = true
		}
	}
	if hasOut && contains(caps.Out, "decisions") {
		capsMap["decisions"] = true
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
	}

	if caps.Tools {
		capsMap["function_calling"] = true
		params = []string{"tools", "tool_choice"}
	}

	if caps.Reranker {
		capsMap["reranker"] = true
	}

	if caps.Embeddings {
		capsMap["embeddings"] = true
	}
	if caps.SupportsReasoning() {
		params = append(params, "reasoning", "reasoning_effort")
	}

	if caps.Context > 0 {
		ctxLen = caps.Context
	}

	return
}

// renderReasoning returns the llama-swap metadata block clients read to build
// a reasoning-effort picker.
func renderReasoning(caps config.ModelCapConfig) (supported bool, efforts []string, meta map[string]any) {
	if !caps.SupportsReasoning() {
		return
	}
	supported = true
	if len(caps.ReasoningEfforts) > 0 {
		efforts = append([]string(nil), caps.ReasoningEfforts...)
	}
	meta = map[string]any{"supported": true}
	if len(efforts) > 0 {
		meta["efforts"] = append([]string(nil), efforts...)
	}
	return
}

// renderReasoningShapes builds the OpenRouter reasoning block, Vercel AI
// Gateway controls and Anthropic capability fields from one capability.
// mandatory is only set when the caller has an explicit upstream value.
func renderReasoningShapes(supported bool, efforts []string, mandatory, mandatoryKnown bool) (*modelReasoning, []modelReasoningOption, []string, map[string]any) {
	if !supported {
		return nil, nil, nil, nil
	}
	or := &modelReasoning{Mandatory: mandatory}
	if !mandatoryKnown {
		or.Mandatory = false
	}
	var options []modelReasoningOption
	if len(efforts) > 0 {
		or.SupportedEfforts = append([]string(nil), efforts...)
		options = []modelReasoningOption{{
			Type:   "effort",
			Values: append([]string(nil), efforts...),
		}}
	}
	effort := map[string]any{"supported": len(efforts) > 0}
	for _, level := range []string{"low", "medium", "high", "max", "xhigh"} {
		effort[level] = map[string]any{"supported": containsFold(efforts, level)}
	}
	disabled := !or.Mandatory
	enabled := false
	for _, level := range efforts {
		if !strings.EqualFold(level, "none") {
			enabled = true
			break
		}
	}
	thinking := map[string]any{
		"supported": true,
		"types": map[string]any{
			"adaptive":      map[string]any{"supported": false},
			"between_tools": map[string]any{"supported": false},
			"disabled":      map[string]any{"supported": disabled},
			"enabled":       map[string]any{"supported": enabled},
		},
	}
	return or, options, []string{"reasoning"}, map[string]any{
		"effort":   effort,
		"thinking": thinking,
	}
}

func containsFold(ss []string, s string) bool {
	for _, v := range ss {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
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

// handleListModels serves the OpenAI-compatible model listing: local models
// (with optional aliases) plus peer models. It lists only what the request's
// model grants let it use, so a client's model picker matches its key.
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
		}
		if status != "" {
			rec.Status = map[string]any{"value": status}
		}
		rec.Architecture, rec.Capabilities, rec.SupportedParameters, rec.ContextLength = renderCapabilities(caps)
		reasoningSupported, reasoningEfforts, reasoningMeta := renderReasoning(caps)
		var anthropicReasoning map[string]any
		rec.Reasoning, rec.ReasoningOptions, rec.Tags, anthropicReasoning = renderReasoningShapes(reasoningSupported, reasoningEfforts, false, false)
		if len(anthropicReasoning) > 0 {
			if rec.Capabilities == nil {
				rec.Capabilities = make(map[string]any)
			}
			for key, value := range anthropicReasoning {
				rec.Capabilities[key] = value
			}
		}
		// context_window mirrors context_length for OpenAI-compatible gateways
		// (e.g. Bifrost) that read the context size from this field name.
		rec.ContextWindow = rec.ContextLength
		// Custom metadata is nested under meta.llamaswap, so its keys never
		// collide with the top-level fields rendered from capabilities and is
		// passed through as configured.
		llamaSwapMetadata := make(map[string]any, len(metadata)+len(internalMetadata)+1)
		for key, value := range metadata {
			llamaSwapMetadata[key] = value
		}
		// Capabilities and discovery are the source of truth when present, so
		// custom metadata is only preserved when nothing was discovered or set.
		if len(reasoningMeta) > 0 {
			llamaSwapMetadata["reasoning"] = reasoningMeta
			delete(llamaSwapMetadata, "reasoning_efforts")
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

		if mc.Unlisted {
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
		upstream := s.localUpstream(r.Context(), id, mc)
		if upstream != hint.Unknown {
			internalMetadata["upstream"] = string(upstream)
		}
		if listModel {
			data = append(data, newRecord(id, mc.Name, mc.Description, mc.Metadata, caps, status, internalMetadata))
		}

		for _, alias := range aliases {
			aliasMetadata := map[string]any{"type": "alias", "modelID": id}
			if upstream != hint.Unknown {
				aliasMetadata["upstream"] = string(upstream)
			}
			data = append(data, newRecord(
				alias,
				mc.Name,
				mc.Description,
				mc.Metadata,
				caps,
				status,
				aliasMetadata,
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
				"",
				map[string]any{"type": "peer", "peerID": peerID},
			))
		}
	}

	for selectorID, selector := range s.cfg.Selectors {
		if !s.cfg.SelectorEnabled(selector) {
			continue
		}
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
		if selector.Strategy == config.SelectorStrategyFit {
			internalMetadata["no_evict"] = selector.Settings.NoEvict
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
			if _, shadowsModel := modelIDs[pin]; shadowsModel || !s.modelNameGranted(r, pin) {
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
	json.NewEncoder(w).Encode(map[string]any{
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
	w.Write([]byte("OK"))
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
	json.NewEncoder(w).Encode(map[string]any{"running": list})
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

// StartPreload fires a background GET / at every model named in
// Hooks.OnStartup.Preload so they are warm before the first real request.
// Preload names are already resolved to real model IDs by config loading.
//
// The GET / only triggers the swap. Success is judged by whether the model's
// process reached StateReady, not by the upstream's response: many upstreams
// (llama-server built without its web UI, kokoro-fastapi, ...) answer "/"
// with 404 even though they are up and serving.
func (s *Server) StartPreload() {
	models := s.cfg.Hooks.OnStartup.Preload
	if len(models) == 0 {
		return
	}
	go func() {
		for _, modelID := range models {
			if !s.local.Handles(modelID) {
				s.logs.ProxyLogs.Warnf("preload: model %s is not a local model, skipping", modelID)
				continue
			}
			if err := s.locks.Check(modelID); err != nil {
				s.logs.ProxyLogs.Infof("preload: skipping model %s: %v", modelID, err)
				continue
			}
			s.logs.ProxyLogs.Infof("preloading model: %s", modelID)

			req, err := http.NewRequestWithContext(s.shutdownCtx, http.MethodGet, "/", nil)
			if err != nil {
				continue
			}
			req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: modelID, ModelID: modelID, Metadata: make(map[string]string)}))

			// Not through route: preload is internal and carries no
			// auth.Identity, so the grant check would refuse it.
			dw := &discardResponseWriter{status: http.StatusOK}
			s.local.ServeHTTP(dw, req)

			success := s.local.RunningModels()[modelID] == process.StateReady
			if !success {
				s.logs.ProxyLogs.Errorf("failed to preload model %s: not ready (status %d)", modelID, dw.status)
			}
			event.Emit(swaputil.ModelPreloadedEvent{ModelName: modelID, Success: success})
		}
	}()
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// redirectRelative sends a redirect whose Location header stays relative to
// the URL the client requested. http.Redirect resolves its destination
// against the server-visible request path, which drops the path prefix when
// llama-swap runs behind a prefix-stripping reverse proxy (a browser resolves
// a relative Location against the URL it actually asked for, so the prefix
// survives). Target must not start with "/".
func redirectRelative(w http.ResponseWriter, target string, code int) {
	w.Header().Set("Location", target)
	w.WriteHeader(code)
}

func handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	redirectRelative(w, "ui/", http.StatusFound)
}

// handleUpstreamRedirect sends /upstream to the Models page. The target uses
// the hash router (ui/#/models) so the document stays mounted at <prefix>/ui/:
// a path route (ui/models) would leave the UI's prefix detection in
// ui/src/lib/apiPath.ts unable to recover the proxy prefix, disconnecting the
// page behind a prefix-stripping reverse proxy.
func handleUpstreamRedirect(w http.ResponseWriter, r *http.Request) {
	redirectRelative(w, "ui/#/models", http.StatusFound)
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

	// Redirect /upstream/model to /upstream/model/ so relative URLs in upstream
	// responses resolve. The Location stays relative so the redirect keeps a
	// reverse proxy's path prefix (see redirectRelative). 301 for GET/HEAD,
	// 308 otherwise to preserve the method.
	//
	// The target is built from the last escaped segment of the requested URL,
	// not from searchName: a slash name ("author/model") arriving as two
	// segments would resolve "author/model/" against /upstream/author/ and
	// double the path, and a colon alias ("model1:high") would parse as a URL
	// scheme (RFC 3986 4.2). "./<segment>/" stays path-relative for both, and
	// reusing the escaped segment keeps %2F-encoded names redirecting to the
	// URL the client actually requested.
	if remainingPath == "/" && !strings.HasSuffix(r.URL.Path, "/") {
		escapedPath := r.URL.EscapedPath()
		newPath := "./" + escapedPath[strings.LastIndex(escapedPath, "/")+1:] + "/"
		if r.URL.RawQuery != "" {
			newPath += "?" + r.URL.RawQuery
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			redirectRelative(w, newPath, http.StatusMovedPermanently)
		} else {
			redirectRelative(w, newPath, http.StatusPermanentRedirect)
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

	s.routePassthrough(w, r, modelID)
}

// peerContextLength keeps the catalog listing and dashboard in sync.
// Prefer the peer's explicit window, then the loaded limits used by vLLM,
// yamz and llama-server. n_ctx_train is only the training limit.
func peerContextLength(record map[string]any) int {
	meta, _ := record["meta"].(map[string]any)
	for _, value := range []any{record["context_length"], record["context_window"], record["max_model_len"], record["max_context"], meta["n_ctx"]} {
		switch n := value.(type) {
		case float64:
			if tokens := int(n); tokens > 0 && float64(tokens) == n {
				return tokens
			}
		case int:
			if n > 0 {
				return n
			}
		}
	}
	return 0
}

// validPeerLimit checks whether a value can be decoded into an int.
// Catalog JSON yields float64, while in-memory records may use Go integers.
func validPeerLimit(value any) bool {
	switch n := value.(type) {
	case nil, int:
		return true
	case float64:
		return float64(int(n)) == n
	default:
		var tokens int
		raw, err := json.Marshal(n)
		return err == nil && json.Unmarshal(raw, &tokens) == nil
	}
}

// filteredPeerNames reports whether an optional array needs a string-only
// copy. Leave other field shapes to the model decoder.
func filteredPeerNames(value any) ([]string, bool) {
	values, _ := value.([]any)
	for _, item := range values {
		if _, ok := item.(string); !ok {
			return anyStringsFromJSON(values), true
		}
	}
	return nil, false
}

// peerCatalogRecord builds the /v1/models entry for a peer model from the
// peer's own entry, so its name, description, context length, capabilities
// and metadata carry through. meta.llamaswap is rewritten to describe the
// model as this instance's peer model. ok is false if the record cannot be
// read as a model entry.
func peerCatalogRecord(fqn, peerID, modelID string, record map[string]any, created int64) (modelRecord, bool) {
	// Catalog snapshots are shared. Copy only the paths being changed.
	copied := false
	copyRecord := func() {
		if !copied {
			record = maps.Clone(record)
			copied = true
		}
	}

	// Some peers (including FastFlowLM) list capability names. Decode those
	// separately so the array cannot invalidate the rest of the record.
	var names []string
	switch record["capabilities"].(type) {
	case []any, []string:
		names = anyStringsFromJSON(record["capabilities"])
		copyRecord()
		delete(record, "capabilities")
	}

	// A peer may use a placeholder such as "auto" for an unknown limit.
	// Drop only invalid limits and keep the shared snapshot intact.
	lengthOK := validPeerLimit(record["context_length"])
	windowOK := validPeerLimit(record["context_window"])
	if !lengthOK || !windowOK {
		copyRecord()
		if !lengthOK {
			delete(record, "context_length")
		}
		if !windowOK {
			delete(record, "context_window")
		}
	}

	for _, key := range []string{"supported_parameters", "tags"} {
		if names, changed := filteredPeerNames(record[key]); changed {
			copyRecord()
			record[key] = names
		}
	}
	reasoning, _ := record["reasoning"].(map[string]any)
	if levels, changed := filteredPeerNames(reasoning["supported_efforts"]); changed {
		copyRecord()
		reasoning = maps.Clone(reasoning)
		reasoning["supported_efforts"] = levels
		record["reasoning"] = reasoning
	}
	options, _ := record["reasoning_options"].([]any)
	var updated []any
	for i, value := range options {
		option, _ := value.(map[string]any)
		if levels, changed := filteredPeerNames(option["values"]); changed {
			if updated == nil {
				copyRecord()
				updated = slices.Clone(options)
				record["reasoning_options"] = updated
			}
			option = maps.Clone(option)
			option["values"] = levels
			updated[i] = option
		}
	}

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
	if rec.ContextLength <= 0 {
		rec.ContextLength = peerContextLength(record)
	}
	if rec.ContextWindow <= 0 {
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
	if len(names) > 0 {
		rec.Capabilities = make(map[string]any)
		for _, name := range names {
			switch name {
			case "vision":
				rec.Capabilities["vision"] = true
			case "tools":
				rec.Capabilities["function_calling"] = true
				rec.SupportedParameters = appendUniqueString(rec.SupportedParameters, "tools", "tool_choice")
			case "reasoning", "thinking":
				rec.Capabilities["reasoning"] = true
			}
		}
	}
	// A llama-server peer publishes modalities in the listing without
	// the corresponding flags that local models expose. Keep explicit
	// peer flags, including false, and leave its architecture intact.
	if rec.Architecture != nil && strings.EqualFold(strings.TrimSpace(rec.OwnedBy), "llamacpp") {
		_, flags, _, _ := renderCapabilities(config.ModelCapConfig{
			In:  anyStringsFromJSON(rec.Architecture["input_modalities"]),
			Out: anyStringsFromJSON(rec.Architecture["output_modalities"]),
		})
		if len(flags) > 0 {
			if rec.Capabilities == nil {
				rec.Capabilities = flags
			} else {
				mergeMissingMap(rec.Capabilities, flags)
			}
		}
	}
	normalizePeerReasoning(&rec, record)
	return rec, true
}

// normalizePeerReasoning carries reasoning metadata across a discovered peer
// boundary. Another llama-swap already sends every shape; a peer that is
// llama-server, OpenRouter, Vercel or another OpenAI-compatible server may
// advertise only one of them. Filling the gaps here means harnesses reading
// this listing see the same shapes whichever peer supplied the model.
func normalizePeerReasoning(rec *modelRecord, record map[string]any) {
	supported := false
	efforts := []string{}
	mandatory := false
	mandatoryKnown := false

	if rec.Reasoning != nil {
		supported = true
		mandatory = rec.Reasoning.Mandatory
		mandatoryKnown = true
		efforts = append(efforts, rec.Reasoning.SupportedEfforts...)
	}
	for _, opt := range rec.ReasoningOptions {
		supported = true
		if opt.Type == "effort" {
			efforts = append(efforts, opt.Values...)
		}
	}
	if ls, ok := rec.Meta["llamaswap"].(map[string]any); ok {
		if rm, ok := ls["reasoning"].(map[string]any); ok {
			delete(rm, "default")
			if b, ok := rm["supported"].(bool); ok && b {
				supported = true
			}
			efforts = append(efforts, anyStringsFromJSON(rm["efforts"])...)
		}
		efforts = append(efforts, anyStringsFromJSON(ls["reasoning_efforts"])...)
	}
	if caps := rec.Capabilities; caps != nil {
		if raw, ok := caps["reasoning"]; ok {
			switch value := raw.(type) {
			case bool:
				if value {
					supported = true
				}
			case map[string]any:
				if b, ok := value["supported"].(bool); ok && b {
					supported = true
				}
				for _, key := range []string{"efforts", "reasoning_efforts"} {
					efforts = append(efforts, anyStringsFromJSON(value[key])...)
				}
			}
		}
		efforts = append(efforts, anyStringsFromJSON(caps["reasoning_efforts"])...)
		if effort, ok := caps["effort"].(map[string]any); ok {
			if b, ok := effort["supported"].(bool); ok && b {
				supported = true
			}
			for _, level := range []string{"low", "medium", "high", "max", "xhigh"} {
				if levelCaps, ok := effort[level].(map[string]any); ok {
					if b, ok := levelCaps["supported"].(bool); ok && b {
						supported = true
						efforts = append(efforts, level)
					}
				}
			}
		}
		if caps["thinking"] == true {
			supported = true
		} else if thinking, ok := caps["thinking"].(map[string]any); ok {
			if b, ok := thinking["supported"].(bool); ok && b {
				supported = true
			}
		}
	}
	if metadata, ok := record["metadata"].(map[string]any); ok {
		if caps, ok := metadata["capabilities"].(map[string]any); ok {
			for _, key := range []string{"reasoning", "reasoning_effort", "thinking"} {
				if b, ok := caps[key].(bool); ok && b {
					supported = true
				}
			}
		}
		if rm, ok := metadata["reasoning"].(map[string]any); ok {
			supported = true
			if b, ok := rm["mandatory"].(bool); ok {
				mandatory = b
				mandatoryKnown = true
			}
			if list := anyStringsFromJSON(rm["supported_efforts"]); len(list) > 0 {
				efforts = append(efforts, list...)
			} else {
				efforts = append(efforts, anyStringsFromJSON(rm["accepted_efforts"])...)
			}
		}
	}
	for _, param := range rec.SupportedParameters {
		if strings.EqualFold(param, "reasoning") || strings.EqualFold(param, "reasoning_effort") || strings.EqualFold(param, "thinking") {
			supported = true
		}
	}
	for _, tag := range rec.Tags {
		if strings.EqualFold(tag, "reasoning") {
			supported = true
		}
	}
	efforts = cleanStrings(efforts)
	if len(efforts) == 0 {
		// Some peers use the listing fields read by capcompat instead of
		// a gateway-specific control. Keep existing levels authoritative.
		for _, key := range []string{"reasoningEfforts", "reasoning_effort_levels"} {
			efforts = append(efforts, anyStringsFromJSON(rec.Capabilities[key])...)
		}
		if supported {
			efforts = append(efforts, anyStringsFromJSON(rec.Capabilities["efforts"])...)
		}
		efforts = append(efforts, anyStringsFromJSON(record["reasoning_efforts"])...)
		efforts = cleanStrings(efforts)
	}
	if len(efforts) > 0 {
		supported = true
	}
	if !supported {
		return
	}

	or, options, _, anthropicReasoning := renderReasoningShapes(true, efforts, mandatory, mandatoryKnown)
	if rec.Reasoning == nil {
		rec.Reasoning = or
	} else if len(rec.Reasoning.SupportedEfforts) == 0 && len(efforts) > 0 {
		rec.Reasoning.SupportedEfforts = append([]string(nil), efforts...)
	}
	if len(rec.ReasoningOptions) == 0 && len(options) > 0 {
		rec.ReasoningOptions = options
	}
	rec.Tags = appendUniqueString(rec.Tags, "reasoning")
	if rec.Capabilities == nil {
		rec.Capabilities = make(map[string]any)
	}
	mergeMissingMap(rec.Capabilities, anthropicReasoning)
	delete(rec.Capabilities, "reasoning")
	delete(rec.Capabilities, "reasoning_efforts")
	rec.SupportedParameters = appendUniqueString(rec.SupportedParameters, "reasoning", "reasoning_effort")

	if rec.Meta == nil {
		rec.Meta = make(map[string]any)
	}
	ls, ok := rec.Meta["llamaswap"].(map[string]any)
	if !ok {
		ls = make(map[string]any)
		rec.Meta["llamaswap"] = ls
	}
	_, _, generatedMeta := renderReasoning(config.ModelCapConfig{
		Reasoning:        true,
		ReasoningEfforts: efforts,
	})
	if existing, ok := ls["reasoning"].(map[string]any); ok {
		delete(existing, "default")
		if _, ok := existing["supported"]; !ok {
			existing["supported"] = true
		}
		if len(efforts) > 0 {
			if _, ok := existing["efforts"]; !ok {
				existing["efforts"] = append([]string(nil), efforts...)
			}
		}
	} else {
		ls["reasoning"] = generatedMeta
	}
	delete(ls, "reasoning_efforts")
}

func mergeMissingMap(dst, src map[string]any) {
	for key, value := range src {
		existing, ok := dst[key]
		if !ok {
			dst[key] = value
			continue
		}
		existingMap, existingOK := existing.(map[string]any)
		valueMap, valueOK := value.(map[string]any)
		if existingOK && valueOK {
			mergeMissingMap(existingMap, valueMap)
		}
	}
}

func anyStringsFromJSON(value any) []string {
	switch v := value.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), v...)
	}
	return nil
}

func cleanStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func appendUniqueString(list []string, values ...string) []string {
	for _, value := range values {
		found := false
		for _, existing := range list {
			if existing == value {
				found = true
				break
			}
		}
		if !found {
			list = append(list, value)
		}
	}
	return list
}

// modelNameGranted reports whether r may use the model a client asks for by
// name, checked against the ID Server.route would check: the active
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

func (s *Server) grantedModelID(name string) string {
	if real, ok := s.cfg.RealModelName(name); ok {
		return real
	}
	if peerID, peerModel, ok := s.cfg.ResolvePeerModel(name); ok {
		return config.PeerModelFQN(peerID, peerModel)
	}
	return name
}
