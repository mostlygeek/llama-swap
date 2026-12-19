package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/stretchr/testify/require"
)

func TestInflightTrackerReportsAssignedGPUsAndSelectorTarget(t *testing.T) {
	tracker := newInflightTrackerWithPublisher(8, func(swaputil.InFlightRequestsEvent) {})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = withSelectorContext(req, "q35")
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{ModelID: "q35-g1"}))
	id := tracker.Add(req, func() {})
	t.Cleanup(func() { tracker.Remove(id) })

	initial := tracker.Current().Requests[0]
	require.Equal(t, "q35-g1", initial.Model)
	require.Equal(t, "q35", initial.RequestedModel)
	require.Empty(t, initial.GPUs, "queued requests have no assigned GPU")

	tracker.SetGPUs(id, []string{"GPU-1", "GPU-2"})
	assigned := tracker.Current().Requests[0]
	require.Equal(t, []string{"GPU-1", "GPU-2"}, assigned.GPUs)
	assigned.GPUs[0] = "mutated"
	require.Equal(t, []string{"GPU-1", "GPU-2"}, tracker.Current().Requests[0].GPUs)
}

func TestInflightMiddlewarePublishesGPUAssignment(t *testing.T) {
	tracker := newInflightTrackerWithPublisher(8, func(swaputil.InFlightRequestsEvent) {})
	handler := CreateInflightMiddleware(tracker, config.Config{})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		swaputil.ReportInflightGPUs(r.Context(), []string{"GPU-1"})
		require.Equal(t, []string{"GPU-1"}, tracker.Current().Requests[0].GPUs)
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, tracker.Current().Requests)
}

func TestUpstreamInflightMiddlewarePublishesGPUAssignment(t *testing.T) {
	tracker := newInflightTrackerWithPublisher(8, func(swaputil.InFlightRequestsEvent) {})
	cfg := config.Config{Models: map[string]config.ModelConfig{"m": {Proxy: "http://127.0.0.1:1"}}}
	handler := CreateUpstreamInflightMiddleware(tracker, cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		swaputil.ReportInflightGPUs(r.Context(), []string{"GPU-1"})
		require.Equal(t, []string{"GPU-1"}, tracker.Current().Requests[0].GPUs)
		w.WriteHeader(http.StatusOK)
	}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/upstream/m/v1/chat/completions", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Empty(t, tracker.Current().Requests)
}

func TestInflightEntryOmitsUnknownGPUAndSelector(t *testing.T) {
	encoded, err := json.Marshal(swaputil.InflightRequestEntry{ID: "1", Model: "m"})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"gpus"`)
	require.NotContains(t, string(encoded), `"requested_model"`)
}
