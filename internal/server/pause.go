package server

import (
	"encoding/json"
	"errors"
	"io"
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

// pauseTarget returns the real ID of the local model named by the request's
// JSON body or model query parameter, or lock.All when it names none. A
// request that tries to name a model and gets it wrong is refused, because
// reading it as lock.All would stop every model. It writes the error response
// when it returns false.
func (s *Server) pauseTarget(w http.ResponseWriter, r *http.Request) (string, bool) {
	// A null body or model must not read as an omitted one: null leaves body
	// nil, and a RawMessage keeps it apart from a missing field.
	body := &struct {
		Model json.RawMessage `json:"model"`
	}{}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestBodyBytes()))
	dec.DisallowUnknownFields()
	err := dec.Decode(&body)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	query := r.URL.Query()
	requested := query.Get("model")
	if err == nil && body != nil {
		if body.Model == nil && !query.Has("model") {
			return lock.All, true
		}
		if body.Model != nil {
			requested = ""
			err = json.Unmarshal(body.Model, &requested)
		}
	}
	if err != nil {
		if bodyErr := bodyTooLargeFrom(err); bodyErr != nil {
			swaputil.SendResponse(w, r, bodyErr.status, bodyErr.message)
			return "", false
		}
		swaputil.SendResponse(w, r, http.StatusBadRequest, "invalid request body: "+err.Error())
		return "", false
	}

	requested = strings.TrimSpace(requested)
	if body == nil || requested == "" {
		swaputil.SendResponse(w, r, http.StatusBadRequest, "model is empty; omit it to apply to every model")
		return "", false
	}
	modelID, found := s.cfg.RealModelName(requested)
	if !found || !s.local.Handles(modelID) {
		swaputil.SendError(w, r, swaputil.ErrNoLocalModelFound)
		return "", false
	}
	return modelID, true
}

func (s *Server) sendPauseResult(w http.ResponseWriter, r *http.Request, modelID string, paused bool, err error) {
	if err != nil {
		s.logs.ProxyLogs.Errorf("failed to save pause state: %v", err)
		swaputil.SendResponse(w, r, http.StatusInternalServerError, "failed to save pause state")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Paused bool   `json:"paused"`
		Model  string `json:"model,omitempty"`
	}{paused, modelID})
}
