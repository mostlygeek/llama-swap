package server

import (
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// audio.cpp UI passthrough. audiocpp_server ships its own web UI and model
// management, so it is served under /audiocpp/ and bound to the reserved
// config.AudioCppModelID model. Requests do not need to name a model. Routes
// are registered in server.go.

func handleAudioCppRedirect(w http.ResponseWriter, r *http.Request) {
	location := "/audiocpp/"
	if r.URL.RawQuery != "" {
		location += "?" + r.URL.RawQuery
	}
	status := http.StatusPermanentRedirect
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		status = http.StatusMovedPermanently
	}
	// #nosec G710 -- relative same-origin redirect (fixed "/audiocpp/" prefix);
	// only the query string is carried over, the host is never user-controlled.
	http.Redirect(w, r, location, status) // nosemgrep: go.lang.security.injection.open-redirect.open-redirect
}

// handleAudioCpp proxies requests under /audiocpp/ to the fixed local
// audio.cpp model.
func (s *Server) handleAudioCpp(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.cfg.Models[config.AudioCppModelID]; !ok || !s.local.Handles(config.AudioCppModelID) {
		swaputil.SendResponse(w, r, http.StatusNotFound, "local model "+config.AudioCppModelID+" not found")
		return
	}

	// Grant first, then locks (upstream routePassthrough semantics).
	if !canUseModel(r, config.AudioCppModelID) {
		swaputil.SendResponse(w, r, http.StatusForbidden, "forbidden: model not allowed: "+config.AudioCppModelID)
		return
	}
	if err := s.locks.Check(config.AudioCppModelID); err != nil {
		swaputil.SendError(w, r, err)
		return
	}

	// Strip the /audiocpp prefix before forwarding. URL.Path and PathValue are
	// decoded, so retain the matching escaped suffix in RawPath exactly as the
	// generic /upstream handler does.
	remainingPath := "/" + strings.TrimPrefix(r.PathValue("audioCppPath"), "/")
	escapedRemaining := swaputil.EscapedPathSuffix(r.URL.EscapedPath(), "/audiocpp")
	r.URL.Path = remainingPath
	r.URL.RawPath = escapedRemaining

	*r = *r.WithContext(swaputil.SetContext(r.Context(), swaputil.ReqContextData{
		ApiKey:   swaputil.ExtractAPIKey(r),
		Model:    config.AudioCppModelID,
		ModelID:  config.AudioCppModelID,
		Metadata: make(map[string]string),
	}))
	s.serveLocalPassthrough(w, r)
}
