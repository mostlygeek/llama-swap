package server

import (
	"net/http"
	"sort"

	"github.com/mostlygeek/llama-swap/internal/process"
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
