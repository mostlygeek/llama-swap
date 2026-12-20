package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/router/scheduler"
	"github.com/stretchr/testify/require"
)

type manualStubRouter struct {
	*stubRouter
	policy      scheduler.PlacementPolicy
	status      scheduler.ManualPlacementStatus
	reassignErr error
}

func (m *manualStubRouter) PlacementStatus(context.Context) (scheduler.ManualPlacementStatus, error) {
	return m.status, nil
}
func (m *manualStubRouter) UpdatePlacementPolicy(_ context.Context, _ string, p scheduler.PlacementPolicy) error {
	m.policy = p
	return nil
}
func (m *manualStubRouter) ReassignPlacementRequest(_ context.Context, id string, revision uint64, model, mode string, gpus []string) (scheduler.ManualRequestStatus, error) {
	if m.reassignErr != nil {
		return scheduler.ManualRequestStatus{}, m.reassignErr
	}
	return scheduler.ManualRequestStatus{ID: id, Revision: revision + 1, Model: model, State: "pending"}, nil
}
func (m *manualStubRouter) PreviewPlacementMove(context.Context, string, []string) (map[string]any, error) {
	return map[string]any{"requiresReload": true}, nil
}
func (m *manualStubRouter) ApplyPlacementMove(context.Context, string, []string) error { return nil }
func (m *manualStubRouter) CancelPlacementMove(context.Context, string) error          { return nil }

func TestServer_PlacementManualAPI(t *testing.T) {
	local := &manualStubRouter{stubRouter: newStubRouter([]string{"m"}, ""), status: scheduler.ManualPlacementStatus{Requests: []scheduler.ManualRequestStatus{{ID: "r1", Revision: 1, Model: "m", State: "pending"}}}}
	cfg := config.Config{Routing: config.RoutingConfig{Router: config.RouterConfig{Use: "capacity", Settings: config.RouterSettings{Capacity: &config.CapacityConfig{Placement: &config.PlacementConfig{}}}}}}
	s := newTestServerWithConfig(cfg, local, newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/placement", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var status scheduler.ManualPlacementStatus
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &status))
	require.Equal(t, "r1", status.Requests[0].ID)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, jsonRequest(http.MethodPut, "/api/placement/policy", `{"model":"m","mode":"prefer","gpus":["GPU-11111111-1111-1111-1111-111111111111"]}`))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "prefer", local.policy.Mode)
	var policyResponse map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &policyResponse))
	responsePolicy := policyResponse["policy"].(map[string]any)
	require.Len(t, responsePolicy, 2)
	require.Equal(t, "prefer", responsePolicy["mode"])
	require.Contains(t, responsePolicy, "gpus")
	local.reassignErr = scheduler.ErrPlacementReassignModel
	w = httptest.NewRecorder()
	s.ServeHTTP(w, jsonRequest(http.MethodPost, "/api/placement/requests/r1", `{"revision":1,"model":"other"}`))
	require.Equal(t, http.StatusBadRequest, w.Code)

	w = httptest.NewRecorder()
	s.ServeHTTP(w, jsonRequest(http.MethodPost, "/api/placement/move", `{"model":"m","gpus":["GPU-11111111-1111-1111-1111-111111111111"]}`))
	require.Equal(t, http.StatusConflict, w.Code)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, jsonRequest(http.MethodPost, "/api/placement/move", `{"model":"m","gpus":["GPU-11111111-1111-1111-1111-111111111111"],"confirm":true}`))
	require.Equal(t, http.StatusAccepted, w.Code)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, jsonRequest(http.MethodDelete, "/api/placement/move", `{"model":"m"}`))
	require.Equal(t, http.StatusNoContent, w.Code)
}

func jsonRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}
