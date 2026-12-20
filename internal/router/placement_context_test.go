package router

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/require"
)

// contextHeaderUpstream records the headers of every inference it serves.
type contextHeaderUpstream struct {
	mu      sync.Mutex
	headers []http.Header
}

func newContextHeaderUpstream(t *testing.T) (*contextHeaderUpstream, *httptest.Server) {
	t.Helper()
	u := &contextHeaderUpstream{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			u.mu.Lock()
			u.headers = append(u.headers, r.Header.Clone())
			u.mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return u, srv
}

func (u *contextHeaderUpstream) requests() []http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]http.Header(nil), u.headers...)
}

func placementContextModelRequest(model string, values ...string) *http.Request {
	r := newRequest(model)
	for _, value := range values {
		r.Header.Add(contextTokensHeader, value)
	}
	return r
}

func placementContextRouter(t *testing.T, maxTokens int) (*Capacity, *contextHeaderUpstream) {
	t.Helper()
	f := newFakeLlamaServer(t)
	upstream, srv := newContextHeaderUpstream(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: maxTokens}}
	r := newPlacementCapacity(t, placementConf(f, srv.URL, model))
	return r, upstream
}

func placementContextGrantedRequest(model string, values ...string) *http.Request {
	return contextOverrideIdentity(placementContextModelRequest(model, values...), auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagContextTokens))
}

func TestRouterPlacement_ContextHeaderConsumedBeforeUpstream(t *testing.T) {
	r, upstream := placementContextRouter(t, 65536)

	for _, tc := range []struct {
		name    string
		request *http.Request
	}{
		{name: "normal request", request: newRequest("m")},
		{name: "empty override", request: placementContextModelRequest("m", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, tc.request)
			require.Equal(t, http.StatusOK, w.Code)
			require.Empty(t, tc.request.Header.Values(contextTokensHeader), "the override header must be consumed")
		})
	}

	headers := upstream.requests()
	require.Len(t, headers, 2)
	for _, header := range headers {
		require.Empty(t, header.Values(contextTokensHeader), "the override header must not reach the upstream")
	}
}

// A cold authorized override launches the one process with exactly the
// requested context, and the control header never reaches the upstream.
func TestRouterPlacement_ContextOverrideColdLoad(t *testing.T) {
	f := newFakeLlamaServer(t)
	upstream, srv := newContextHeaderUpstream(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536}}
	r := newPlacementCapacity(t, placementConf(f, srv.URL, model))

	request := placementContextGrantedRequest("m", "65536")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, request)

	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, request.Header.Values(contextTokensHeader), "the override header must be consumed")
	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1, "one request must launch exactly one child")
	requireArgValue(t, fileLines(t, f.argsFile), "--ctx-size", "65536")

	headers := upstream.requests()
	require.Len(t, headers, 1)
	require.Empty(t, headers[0].Values(contextTokensHeader), "the override header must not reach the upstream")
}

// Without the header nothing changes: the launch uses the model's context and
// no context flag is added.
func TestRouterPlacement_NoContextOverrideKeepsDefaultContext(t *testing.T) {
	f := newFakeLlamaServer(t)
	upstream, srv := newContextHeaderUpstream(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536}}
	r := newPlacementCapacity(t, placementConf(f, srv.URL, model))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))

	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1)
	argv := fileLines(t, f.argsFile)
	requireNoArg(t, argv, "--ctx-size")
	requireNoArg(t, argv, "-c")
	require.Len(t, upstream.requests(), 1)
}

func TestRouterPlacement_ContextOverrideRejections(t *testing.T) {
	r, upstream := placementContextRouter(t, 65536)

	for _, tc := range []struct {
		name    string
		request *http.Request
		status  int
		body    string
	}{
		{name: "oversize", request: placementContextGrantedRequest("m", "65537"), status: http.StatusBadRequest, body: "maximum"},
		{name: "malformed", request: placementContextGrantedRequest("m", "12k"), status: http.StatusBadRequest, body: "decimal"},
		{name: "zero", request: placementContextGrantedRequest("m", "0"), status: http.StatusBadRequest, body: "positive"},
		{name: "duplicate", request: placementContextGrantedRequest("m", "1024", "2048"), status: http.StatusBadRequest, body: "once"},
		{name: "unauthenticated", request: placementContextModelRequest("m", "1024"), status: http.StatusForbidden, body: "credential"},
		{name: "anonymous flag grant", request: contextOverrideIdentity(placementContextModelRequest("m", "1024"), auth.CredentialNone, grant.AllowHeaderFlag(auth.FlagContextTokens)), status: http.StatusForbidden, body: "credential"},
		{name: "model grant", request: contextOverrideIdentity(placementContextModelRequest("m", "1024"), auth.CredentialBearer, grant.Model("m")), status: http.StatusForbidden, body: "allowHeaderFlag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, tc.request)
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Body.String(), tc.body)
			require.Empty(t, tc.request.Header.Values(contextTokensHeader), "a refused override is still consumed")
			require.Empty(t, upstream.requests(), "a refused override must not reach the upstream")
		})
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, newRequest("m"))
	require.Equal(t, http.StatusOK, w.Code, "refusals must not disturb normal serving")
}

func TestRouterPlacement_ContextOverrideDisabledConsumesHeader(t *testing.T) {
	r, upstream := placementContextRouter(t, 0)

	request := placementContextGrantedRequest("m", "1024")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, request)

	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "not enabled")
	require.Empty(t, request.Header.Values(contextTokensHeader), "a disabled override is still consumed")
	require.Empty(t, upstream.requests())
}

// A credential with the context flag may replace an idle resident after the requested
// context has passed placement feasibility checks.
func TestRouterPlacement_AuthorizedContextOverrideReloadsIdleResident(t *testing.T) {
	f := newFakeLlamaServer(t)
	upstream, srv := newContextHeaderUpstream(t)
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536}}
	r := newPlacementCapacity(t, placementConf(f, srv.URL, model))

	w := httptest.NewRecorder()
	r.ServeHTTP(w, placementContextGrantedRequest("m", "65536"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 1), 1)
	initialArgs := fileLines(t, f.argsFile)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, contextOverrideIdentity(placementContextModelRequest("m", "1024"), auth.CredentialBearer, grant.Model("m")))
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Len(t, fileLines(t, f.launchFile), 1, "an unauthorized context request must not reload the resident")
	require.Len(t, upstream.requests(), 1)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, placementContextGrantedRequest("m", "1024"))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, waitForFileLines(t, f.launchFile, 2), 2, "the authorized context change must reload the process")
	requireArgValue(t, initialArgs, "--ctx-size", "65536")
	requireArgValue(t, fileLines(t, f.argsFile), "--ctx-size", "1024")
	require.Len(t, upstream.requests(), 2)
}

// An authorized incompatible context waits for active work, then reloads with
// its own context without interrupting the first request.
func TestRouterPlacement_AuthorizedContextOverrideDrainsActiveLoad(t *testing.T) {
	f := newFakeLlamaServer(t)
	var health atomic.Bool
	var served atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			if health.Load() {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			served.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	model := config.ModelConfig{
		Placement:     &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536},
		CheckEndpoint: "/health",
	}
	conf := placementConf(f, upstream.URL, model)
	conf.HealthCheckTimeout = 30
	r := newPlacementCapacity(t, conf)

	first := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, placementContextGrantedRequest("m", "65536"))
		first <- w.Code
	}()
	waitForFileLines(t, f.launchFile, 1)
	initialArgs := fileLines(t, f.argsFile)

	second := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, placementContextGrantedRequest("m", "1024"))
		second <- w.Code
	}()
	select {
	case code := <-second:
		t.Fatalf("authorized transition completed before active work drained: HTTP %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	require.Len(t, fileLines(t, f.launchFile), 1, "the active process must not be replaced while its request is running")

	health.Store(true)
	select {
	case code := <-first:
		require.Equal(t, http.StatusOK, code)
	case <-time.After(10 * time.Second):
		t.Fatal("the overridden load did not finish")
	}
	select {
	case code := <-second:
		require.Equal(t, http.StatusOK, code)
	case <-time.After(10 * time.Second):
		t.Fatal("the authorized context reload did not finish")
	}
	require.Equal(t, int32(2), served.Load())
	require.Len(t, waitForFileLines(t, f.launchFile, 2), 2)
	requireArgValue(t, initialArgs, "--ctx-size", "65536")
	requireArgValue(t, fileLines(t, f.argsFile), "--ctx-size", "1024")
}

func TestRouterPlacement_AuthorizedContextOverrideWaitsForActiveInference(t *testing.T) {
	f := newFakeLlamaServer(t)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	t.Cleanup(release)
	var served atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" && served.Add(1) == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 8000, MaxContextTokens: 65536}}
	r := newPlacementCapacity(t, placementConf(f, upstream.URL, model))

	first := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, placementContextGrantedRequest("m", "16384"))
		first <- w.Code
	}()
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first inference did not reach the upstream")
	}
	waitForFileLines(t, f.launchFile, 1)
	initialArgs := fileLines(t, f.argsFile)

	second := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, placementContextGrantedRequest("m", "65536"))
		second <- w.Code
	}()
	select {
	case code := <-second:
		t.Fatalf("context transition returned while the first inference was active: HTTP %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	require.Len(t, fileLines(t, f.launchFile), 1, "the active process must remain loaded until inference completes")

	release()
	select {
	case code := <-first:
		require.Equal(t, http.StatusOK, code)
	case <-time.After(5 * time.Second):
		t.Fatal("first inference did not finish")
	}
	select {
	case code := <-second:
		require.Equal(t, http.StatusOK, code)
	case <-time.After(5 * time.Second):
		t.Fatal("authorized context reload did not finish after inference drained")
	}
	require.Len(t, waitForFileLines(t, f.launchFile, 2), 2)
	requireArgValue(t, initialArgs, "--ctx-size", "16384")
	requireArgValue(t, fileLines(t, f.argsFile), "--ctx-size", "65536")
	require.EqualValues(t, 2, served.Load())
}

func TestRouterPlacement_ForceUnknownGPUIsBadRequest(t *testing.T) {
	r, upstream := placementContextRouter(t, 1024)
	req := contextOverrideIdentity(placementContextModelRequest("m"), auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagGPU))
	req.Header.Set(placementGPUHeader, "force:GPU-33333333-3333-3333-3333-333333333333")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "forced GPU UUID is not configured")
	require.Empty(t, upstream.requests())
}

func TestRouterPlacement_ForceUnknownGPUWithResidentIsBadRequest(t *testing.T) {
	r, upstream := placementContextRouter(t, 1024)
	initial := httptest.NewRecorder()
	r.ServeHTTP(initial, newRequest("m"))
	require.Equal(t, http.StatusOK, initial.Code)

	req := contextOverrideIdentity(placementContextModelRequest("m"), auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagGPU))
	req.Header.Set(placementGPUHeader, "force:GPU-33333333-3333-3333-3333-333333333333")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "forced GPU UUID is not configured")
	require.Len(t, upstream.requests(), 1, "invalid override must not reach upstream")
}

func TestRouterPlacement_InvalidSplitWithResidentIsBadRequest(t *testing.T) {
	r, upstream := placementContextRouter(t, 1024)
	initial := httptest.NewRecorder()
	r.ServeHTTP(initial, newRequest("m"))
	require.Equal(t, http.StatusOK, initial.Code)

	req := contextOverrideIdentity(placementContextModelRequest("m"), auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagGPU))
	req.Header.Set(placementGPUHeader, "split:"+testGPU0+","+testGPU1)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "split policy requires a compatible")
	require.Len(t, upstream.requests(), 1, "invalid override must not reach upstream")
}

func TestRouterPlacement_ContextModeRequiresActivePlacement(t *testing.T) {
	model := config.ModelConfig{Placement: &config.ModelPlacement{SingleMiB: 1, MaxContextTokens: 1024}}
	capacity := &config.CapacityConfig{Placement: &config.PlacementConfig{
		GPUs: []config.PlacementGPU{{UUID: testGPU0, CapacityMiB: 1}},
	}}

	require.False(t, placementMode(config.Config{}))
	require.False(t, placementMode(config.Config{
		Models: map[string]config.ModelConfig{"m": model},
		Routing: config.RoutingConfig{Router: config.RouterConfig{
			Use:      "group",
			Settings: config.RouterSettings{Capacity: capacity},
		}},
	}), "capacity settings alone must not enable placement controls")
	require.True(t, placementMode(config.Config{
		Models: map[string]config.ModelConfig{"m": model},
		Routing: config.RoutingConfig{Router: config.RouterConfig{
			Use:      "capacity",
			Settings: config.RouterSettings{Capacity: capacity},
		}},
	}))

	require.Equal(t, 1024, placementContextLimit(map[string]config.ModelConfig{"m": model}, "m"))
	require.Zero(t, placementContextLimit(map[string]config.ModelConfig{"m": model}, "missing"))
	require.Zero(t, placementContextLimit(map[string]config.ModelConfig{"m": {}}, "m"))
}

func TestPlacement_Manual_M14(t *testing.T) {
	capacity, upstream := placementContextRouter(t, 1024)
	req := placementContextModelRequest("m")
	req.Header.Set(placementGPUHeader, "force:"+testGPU0)
	recorder := httptest.NewRecorder()
	capacity.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.Empty(t, req.Header.Get(placementGPUHeader), "rejected override must be consumed")
	require.Empty(t, upstream.requests(), "unauthorized override must not reach upstream")
}
