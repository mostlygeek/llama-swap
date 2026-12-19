package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

type manualPlacementBody struct {
	Mode     string   `json:"mode"`
	GPUs     []string `json:"gpus"`
	Revision uint64   `json:"revision"`
	Model    string   `json:"model"`
	Confirm  bool     `json:"confirm"`
}

func (s *Server) manualPlacementRouter(w http.ResponseWriter) (router.ManualPlacementRouter, bool) {
	control, ok := s.local.(router.ManualPlacementRouter)
	if !ok {
		http.Error(w, "manual placement is not enabled", http.StatusNotFound)
		return nil, false
	}
	return control, true
}

func (s *Server) handleAPIPlacementStatus(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	status, err := control.PlacementStatus(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeManualJSON(w, http.StatusOK, status)
}

func (s *Server) handleAPIPlacementPolicy(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	var body manualPlacementBody
	if err := decodeManualPlacementBody(w, r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Model == "" {
		http.Error(w, "model is required", http.StatusBadRequest)
		return
	}
	if err := control.UpdatePlacementPolicy(r.Context(), body.Model, scheduler.PlacementPolicy{Mode: body.Mode, GPUs: body.GPUs}); err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	writeManualJSON(w, http.StatusOK, map[string]any{"model": body.Model, "policy": body, "applied": true, "moved": false})
}

func (s *Server) handleAPIPlacementMovePreview(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	var body manualPlacementBody
	if err := decodeManualPlacementBody(w, r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Model == "" {
		http.Error(w, "model is required", http.StatusBadRequest)
		return
	}
	impact, err := control.PreviewPlacementMove(r.Context(), body.Model, body.GPUs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeManualJSON(w, http.StatusOK, impact)
}

func (s *Server) handleAPIPlacementReassign(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	var body manualPlacementBody
	if err := decodeManualPlacementBody(w, r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	status, err := control.ReassignPlacementRequest(r.Context(), r.PathValue("id"), body.Revision, body.Model, body.Mode, body.GPUs)
	if err != nil {
		code := http.StatusConflict
		if strings.Contains(err.Error(), "request not found") || errors.Is(err, scheduler.ErrModelNotFound) {
			code = http.StatusNotFound
		}
		if strings.Contains(err.Error(), "GPU UUID") || strings.Contains(err.Error(), "policy") {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	writeManualJSON(w, http.StatusOK, status)
}

func (s *Server) handleAPIPlacementMove(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	var body manualPlacementBody
	if err := decodeManualPlacementBody(w, r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Model == "" || len(body.GPUs) == 0 {
		http.Error(w, "model and target GPUs are required", http.StatusBadRequest)
		return
	}
	if !body.Confirm {
		http.Error(w, "move requires confirm=true after reviewing its preview", http.StatusConflict)
		return
	}
	if err := control.ApplyPlacementMove(r.Context(), body.Model, body.GPUs); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	w.WriteHeader(http.StatusAccepted)
}

func decodeManualPlacementBody(w http.ResponseWriter, r *http.Request, out *manualPlacementBody) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("request body must contain exactly one JSON object")
	}
	return nil
}

func writeManualJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
