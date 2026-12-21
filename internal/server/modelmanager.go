package server

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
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

// RunningModelConfigs returns the configs associated with loaded local
// processes, including models retained by a retiring router.
func (s *Server) RunningModelConfigs() map[string]config.ModelConfig {
	provider, ok := s.local.(interface {
		RunningModelConfigs() map[string]config.ModelConfig
	})
	if !ok {
		return nil
	}
	return provider.RunningModelConfigs()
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
	if len(models) == 0 {
		return errors.New("no loaded models to unload")
	}
	placement, ok := s.local.(interface {
		UnloadModelsIfIdle(context.Context, []string) ([]string, error)
	})
	if !ok {
		return errors.New("router does not support safe per-model unload")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blockers, err := placement.UnloadModelsIfIdle(ctx, models)
	if err != nil {
		return err
	}
	if len(blockers) > 0 {
		return errors.New("active requests prevent unloading: " + strings.Join(blockers, ", "))
	}
	return nil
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
