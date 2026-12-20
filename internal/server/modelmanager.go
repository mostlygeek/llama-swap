package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// SetModelManager routes /api/manager/* to m. Call before serving.
func (s *Server) SetModelManager(m http.Handler) {
	s.manager = m
}

func (s *Server) handleModelManager(w http.ResponseWriter, r *http.Request) {
	if s.manager == nil {
		swaputil.SendResponse(w, r, http.StatusNotFound, "model manager not available")
		return
	}
	s.manager.ServeHTTP(w, r)
}

// RunningModels lists local models that are not stopped.
func (s *Server) RunningModels() []string {
	var out []string
	for id, st := range s.local.RunningModels() {
		if st != process.StateStopped {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// InflightCount is the number of model requests being served.
func (s *Server) InflightCount() int {
	s.inflight.mu.RLock()
	defer s.inflight.mu.RUnlock()
	return len(s.inflight.requests)
}

// UnloadModelsWhenIdle holds the request admission lock while stopping the
// requested local models, so no active request is cancelled and new requests
// cannot race model shutdown.
func (s *Server) UnloadModelsWhenIdle(models []string) error {
	s.inflight.mu.Lock()
	defer s.inflight.mu.Unlock()
	for _, req := range s.inflight.requests {
		if req.entry.Model != "" {
			return errors.New("active inference requests are still running; wait for them before unloading models")
		}
	}
	if len(models) == 0 {
		return errors.New("no loaded models to unload")
	}
	s.local.Unload(0, models...)
	deadline := time.Now().Add(30 * time.Second)
	for {
		running := s.local.RunningModels()
		var remaining []string
		for _, id := range models {
			if _, ok := running[id]; ok {
				remaining = append(remaining, id)
			}
		}
		if len(remaining) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("models did not stop in time: " + strings.Join(remaining, ", "))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *Server) ModelManagerPlacementStatus() (map[string]any, bool) {
	placement, ok := s.local.(router.ManualPlacementRouter)
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	status, err := placement.PlacementStatus(ctx)
	if err != nil {
		return nil, false
	}
	return map[string]any{"gpus": status.GPUs, "instances": status.Instances}, true
}
