package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// handleAPIPause locks every local model, or the one the request names, and
// then unloads what it locked. Locking first means the router's start gate
// refuses every swap the unload does not cancel. Requests already in progress
// are stopped with their model. It returns once the models have stopped.
func (s *Server) handleAPIPause(w http.ResponseWriter, r *http.Request) {
	modelID, ok := s.pauseTarget(w, r)
	if !ok {
		return
	}
	err := s.locks.Lock(modelID, func() {
		if modelID == lock.All {
			s.logs.ProxyLogs.Info("inference paused")
			s.local.Unload(0)
			return
		}
		s.logs.ProxyLogs.Infof("model %s inference paused", modelID)
		s.local.Unload(0, modelID)
	})
	s.sendPauseResult(w, r, modelID, true, err)
}

// handleAPIResume lets requests through again. Models load on the next request
// as usual. It waits for a pause still unloading models.
func (s *Server) handleAPIResume(w http.ResponseWriter, r *http.Request) {
	modelID, ok := s.pauseTarget(w, r)
	if !ok {
		return
	}
	err := s.locks.Unlock(modelID)
	if err == nil {
		if modelID == lock.All {
			s.logs.ProxyLogs.Info("inference resumed")
		} else {
			s.logs.ProxyLogs.Infof("model %s inference resumed", modelID)
		}
	}
	s.sendPauseResult(w, r, modelID, false, err)
}

// pauseTarget returns the real ID of the model in the request's path, or
// lock.All on the routes without one. It writes the error response when it
// returns false.
func (s *Server) pauseTarget(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !strings.HasSuffix(r.Pattern, "/{model...}") {
		return lock.All, true
	}
	return s.localModelFromPath(w, r)
}

func (s *Server) sendPauseResult(w http.ResponseWriter, r *http.Request, modelID string, paused bool, err error) {
	if err != nil {
		s.logs.ProxyLogs.Errorf("failed to save pause state: %v", err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to save pause state")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct { // #nosec G104 -- best-effort JSON write; the status was already sent
		Paused bool   `json:"paused"`
		Model  string `json:"model,omitempty"`
	}{paused, modelID})
}
