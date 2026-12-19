package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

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

type manualCancelMoveBody struct {
	Model string `json:"model"`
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
		http.Error(w, err.Error(), placementHTTPStatus(err))
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	writeManualJSON(w, http.StatusOK, map[string]any{"model": body.Model, "policy": map[string]any{"mode": body.Mode, "gpus": body.GPUs}})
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
		http.Error(w, err.Error(), placementHTTPStatus(err))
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
		http.Error(w, err.Error(), placementHTTPStatus(err))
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
		http.Error(w, err.Error(), placementHTTPStatus(err))
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) handleAPICancelPlacementMove(w http.ResponseWriter, r *http.Request) {
	control, ok := s.manualPlacementRouter(w)
	if !ok {
		return
	}
	var body manualCancelMoveBody
	if err := decodeManualPlacementBody(w, r, &body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body.Model == "" {
		http.Error(w, "model is required", http.StatusBadRequest)
		return
	}
	if err := control.CancelPlacementMove(r.Context(), body.Model); err != nil {
		http.Error(w, err.Error(), placementHTTPStatus(err))
		return
	}
	event.Emit(swaputil.PlacementChangedEvent{Model: body.Model})
	w.WriteHeader(http.StatusNoContent)
}

func placementHTTPStatus(err error) int {
	switch {
	case errors.Is(err, scheduler.ErrPlacementRequestNotFound), errors.Is(err, scheduler.ErrPlacementMoveNotFound), errors.Is(err, scheduler.ErrModelNotFound), errors.Is(err, scheduler.ErrManualPlacementDisabled):
		return http.StatusNotFound
	case errors.Is(err, scheduler.ErrPlacementRevisionConflict), errors.Is(err, scheduler.ErrPlacementRequestDispatched), errors.Is(err, scheduler.ErrPlacementMoveConflict), errors.Is(err, scheduler.ErrPlacementMoveBlocked):
		return http.StatusConflict
	case errors.Is(err, scheduler.ErrPlacementInvalidInput), errors.Is(err, scheduler.ErrPlacementReassignModel):
		return http.StatusBadRequest
	default:
		return http.StatusServiceUnavailable
	}
}

func decodeManualPlacementBody(w http.ResponseWriter, r *http.Request, out any) error {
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
