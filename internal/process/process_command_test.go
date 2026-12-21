package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/tidwall/gjson"
)

const (
	testStartTimeout    = 3 * time.Second
	testStopTimeout     = 2 * time.Second
	testReturnTimeout   = 1 * time.Second
	testPollInterval    = 20 * time.Millisecond
	testLogPollInterval = 10 * time.Millisecond
)

func TestProcess_ApplyReasoningEffort(t *testing.T) {
	reasoning := config.ModelReasoningConfig{
		Default: "medium",
		Efforts: map[string]int{"none": 0, "low": 1024, "medium": 2048, "high": 4096, "xhigh": 8192},
	}

	request := func(path, body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		return r
	}

	t.Run("selected effort forwards dynamic controls", func(t *testing.T) {
		r := request("/v1/chat/completions", `{"reasoning_effort":"high"}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, true, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if got := gjson.GetBytes(body, "thinking_budget_tokens").Int(); got != 4096 {
			t.Errorf("thinking_budget_tokens = %d, want 4096", got)
		}
		if !gjson.GetBytes(body, "chat_template_kwargs.enable_thinking").Bool() {
			t.Error("enable_thinking = false, want true")
		}
		if gjson.GetBytes(body, "reasoning_effort").Exists() {
			t.Error("reasoning_effort was forwarded")
		}
	})

	t.Run("none disables thinking", func(t *testing.T) {
		r := request("/v1/chat/completions", `{"reasoning_effort":"none"}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, true, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if got := gjson.GetBytes(body, "thinking_budget_tokens").Int(); got != 0 {
			t.Errorf("thinking_budget_tokens = %d, want 0", got)
		}
		if gjson.GetBytes(body, "chat_template_kwargs.enable_thinking").Bool() {
			t.Error("enable_thinking = true, want false")
		}
	})

	t.Run("default preserves startup behavior", func(t *testing.T) {
		r := request("/v1/chat/completions", `{"reasoning_effort":"default"}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, false, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "thinking_budget_tokens").Exists() || gjson.GetBytes(body, "reasoning_effort").Exists() {
			t.Errorf("default body = %s, want no overrides", body)
		}
	})

	t.Run("fixed upstream rejects explicit effort", func(t *testing.T) {
		r := request("/v1/chat/completions", `{"reasoning_effort":"low"}`)
		w := httptest.NewRecorder()
		if ok := applyReasoningEffort(w, r, "qwopus", reasoning, false, "llama.cpp was started with a fixed reasoning budget"); ok {
			t.Fatal("applyReasoningEffort returned true")
		}
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "fixed reasoning budget") {
			t.Errorf("status=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("unsupported model rejects effort", func(t *testing.T) {
		r := request("/v1/chat/completions", `{"reasoning_effort":"low"}`)
		w := httptest.NewRecorder()
		if ok := applyReasoningEffort(w, r, "plain", config.ModelReasoningConfig{}, true, ""); ok {
			t.Fatal("applyReasoningEffort returned true")
		}
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not supported") {
			t.Errorf("status=%d body=%s", w.Code, w.Body.String())
		}
	})

	for _, tc := range []struct {
		effort string
		budget int64
		enable bool
	}{
		{"none", 0, false},
		{"low", 1024, true},
		{"medium", 2048, true},
		{"high", 4096, true},
		{"xhigh", 8192, true},
	} {
		t.Run("responses nested "+tc.effort, func(t *testing.T) {
			r := request("/v1/responses", `{"reasoning":{"effort":"`+tc.effort+`"}}`)
			if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus-test", reasoning, true, ""); !ok {
				t.Fatal("applyReasoningEffort returned false")
			}
			body, _ := io.ReadAll(r.Body)
			if got := gjson.GetBytes(body, "thinking_budget_tokens").Int(); got != tc.budget {
				t.Errorf("thinking_budget_tokens = %d, want %d", got, tc.budget)
			}
			if got := gjson.GetBytes(body, "chat_template_kwargs.enable_thinking").Bool(); got != tc.enable {
				t.Errorf("enable_thinking = %v, want %v", got, tc.enable)
			}
			if gjson.GetBytes(body, "reasoning").Exists() {
				t.Errorf("nested reasoning selector was forwarded: %s", body)
			}
		})
	}

	t.Run("responses nested default preserves startup behavior", func(t *testing.T) {
		r := request("/v1/responses", `{"reasoning":{"effort":"default"}}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, false, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if gjson.GetBytes(body, "reasoning").Exists() || gjson.GetBytes(body, "thinking_budget_tokens").Exists() {
			t.Errorf("default body = %s, want no overrides", body)
		}
	})

	t.Run("responses omitted effort preserves request", func(t *testing.T) {
		r := request("/v1/responses", `{"input":"hello"}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, false, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"input":"hello"}` {
			t.Errorf("body = %s", body)
		}
	})

	t.Run("responses top level compatibility alias", func(t *testing.T) {
		r := request("/v1/responses", `{"reasoning_effort":"low"}`)
		if ok := applyReasoningEffort(httptest.NewRecorder(), r, "qwopus", reasoning, true, ""); !ok {
			t.Fatal("applyReasoningEffort returned false")
		}
		body, _ := io.ReadAll(r.Body)
		if got := gjson.GetBytes(body, "thinking_budget_tokens").Int(); got != 1024 || gjson.GetBytes(body, "reasoning_effort").Exists() {
			t.Errorf("compatibility body = %s", body)
		}
	})

	t.Run("responses rejects both selector forms", func(t *testing.T) {
		r := request("/v1/responses", `{"reasoning_effort":"low","reasoning":{"effort":"high"}}`)
		w := httptest.NewRecorder()
		if ok := applyReasoningEffort(w, r, "qwopus", reasoning, true, ""); ok {
			t.Fatal("applyReasoningEffort returned true")
		}
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "cannot both") {
			t.Errorf("status=%d body=%s", w.Code, w.Body.String())
		}
	})

	for _, tc := range []struct {
		name      string
		reasoning config.ModelReasoningConfig
		dynamic   bool
		reason    string
	}{
		{"unsupported model", config.ModelReasoningConfig{}, true, ""},
		{"fixed budget", reasoning, false, "llama.cpp was started with a fixed reasoning budget"},
		{"old build", reasoning, false, "llama.cpp does not support per-request reasoning budgets"},
		{"unknown build", reasoning, false, "llama.cpp does not support per-request reasoning budgets"},
	} {
		t.Run("responses nested "+tc.name+" rejects", func(t *testing.T) {
			r := request("/v1/responses", `{"reasoning":{"effort":"low"}}`)
			w := httptest.NewRecorder()
			if ok := applyReasoningEffort(w, r, "qwopus", tc.reasoning, tc.dynamic, tc.reason); ok {
				t.Fatal("applyReasoningEffort returned true")
			}
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", w.Code)
			}
		})
	}
}

func TestProcessCommand_ResponsesReasoningAlias(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  canonical:
    cmd: llama-server --port ${PORT}
    aliases: [MODEL_ALIAS]
    capabilities:
      max_output_tokens: 4096
      reasoning:
        default: medium
        efforts:
          none: 0
          low: 1024
          medium: 2048
`))
	if err != nil {
		t.Fatalf("LoadConfigFromReader: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
"model":"MODEL_ALIAS","input":"test","reasoning":{"effort":"low"}}`))
	req.Header.Set("Content-Type", "application/json")
	data, err := swaputil.FetchContext(req, cfg)
	if err != nil {
		t.Fatalf("FetchContext: %v", err)
	}
	if data.ModelID != "canonical" {
		t.Fatalf("ModelID = %q, want canonical", data.ModelID)
	}

	var upstreamBody []byte
	p := &ProcessCommand{id: data.ModelID, config: cfg.Models[data.ModelID]}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !applyReasoningEffort(w, r, p.id, p.config.Capabilities.Reasoning, true, "") {
			return
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	})
	p.handler.Store(&handler)
	p.ServeHTTP(httptest.NewRecorder(), req)

	if gjson.GetBytes(upstreamBody, "model").String() != "MODEL_ALIAS" {
		t.Errorf("upstream model = %s, want MODEL_ALIAS", upstreamBody)
	}
	if gjson.GetBytes(upstreamBody, "reasoning.effort").Exists() || gjson.GetBytes(upstreamBody, "reasoning_effort").Exists() {
		t.Errorf("reasoning selector was forwarded: %s", upstreamBody)
	}
	if got := gjson.GetBytes(upstreamBody, "thinking_budget_tokens").Int(); got != 1024 {
		t.Errorf("thinking_budget_tokens = %d, want 1024", got)
	}
	if !gjson.GetBytes(upstreamBody, "chat_template_kwargs.enable_thinking").Bool() {
		t.Errorf("enable_thinking = false, want true")
	}
}

func TestProcess_SupportsThinkingBudgetBuildInfo(t *testing.T) {
	for _, tc := range []struct {
		buildInfo string
		want      bool
	}{
		{"b8604-deadbee", false},
		{"b8605-0fcb376", true},
		{"b9000-deadbee", true},
		{"unknown", false},
		{"b9000-custom", false},
	} {
		if got := supportsThinkingBudgetBuildInfo(tc.buildInfo); got != tc.want {
			t.Errorf("supportsThinkingBudgetBuildInfo(%q) = %v, want %v", tc.buildInfo, got, tc.want)
		}
	}
}

func newProcessCommand(t *testing.T, conf config.ModelConfig) *ProcessCommand {
	t.Helper()
	logger := logmon.NewWriter(io.Discard)
	p, err := New(context.Background(), t.Name(), conf, logger, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// runAsync starts Run in a goroutine and waits until the process is ready,
// matching the new interface contract where Run blocks until the process is
// terminated. Returns a channel that delivers Run's eventual error.
func runAsync(t *testing.T, p *ProcessCommand) <-chan error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- p.Run(testStartTimeout) }()
	ctx, cancel := context.WithTimeout(context.Background(), testStartTimeout)
	defer cancel()
	if err := p.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	return ch
}

// waitForState polls until the process reaches want, failing the test if it
// does not get there in time.
func waitForState(t *testing.T, p *ProcessCommand, want ProcessState) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := p.State(); got == want {
			return
		}
		time.Sleep(testPollInterval)
	}
	t.Fatalf("state is %s, want %s", p.State(), want)
}

// TestProcessCommand_EnsureReadyDuringStop is the regression test for issue
// #946: a caller that wants the process serving while it is being stopped must
// wait for the stop to finish and then get a freshly started process, instead
// of hanging forever.
//
// -ignore-sig-term makes the upstream survive the graceful signal, so the
// process sits in StateStopping for the whole unload timeout rather than
// milliseconds. That is the deterministic form of the reporter's `kill -STOP`
// reproduction: EnsureReady is provably called mid-stop.
func TestProcessCommand_EnsureReadyDuringStop(t *testing.T) {
	skipIfNoSimpleResponder(t)

	cmd, port := simpleResponderCmd(t, "-silent", "-ignore-sig-term")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady: %v", err)
	}

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		p.Stop(testStopTimeout) //nolint: errcheck
	}()

	waitForState(t, p, StateStopping)

	if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
		t.Fatalf("EnsureReady during stop: %v", err)
	}
	if got := p.State(); got != StateReady {
		t.Errorf("State() = %s, want %s", got, StateReady)
	}

	select {
	case <-stopDone:
	case <-time.After(testReturnTimeout):
		t.Error("Stop did not return")
	}
}

// TestProcessCommand_EnsureReadyIsIdempotent covers the settled states:
// EnsureReady on a ready process is a no-op, and it reports an error once the
// process has been shut down.
func TestProcessCommand_EnsureReadyIsIdempotent(t *testing.T) {
	skipIfNoSimpleResponder(t)

	parentCtx, cancelParent := context.WithCancel(context.Background())
	logger := logmon.NewWriter(io.Discard)
	cmd, port := simpleResponderCmd(t, "-silent")
	p, err := New(parentCtx, t.Name(), config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	}, logger, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) }) //nolint: errcheck

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for i := 0; i < 3; i++ {
		if err := p.EnsureReady(ctx, testStartTimeout); err != nil {
			t.Fatalf("EnsureReady call %d: %v", i+1, err)
		}
		if got := p.State(); got != StateReady {
			t.Fatalf("State() = %s after call %d, want %s", got, i+1, StateReady)
		}
	}

	cancelParent()
	waitForState(t, p, StateShutdown)
	if err := p.EnsureReady(ctx, testStartTimeout); err == nil {
		t.Error("EnsureReady after shutdown: expected error, got nil")
	}
}

func TestProcessCommand_StartStop(t *testing.T) {
	skipIfNoSimpleResponder(t)

	cmd, port := simpleResponderCmd(t, "-silent", "-respond hello")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	req := httptest.NewRequest("GET", "/test", nil)

	// before start: no handler
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("before start: expected 503, got %d", rr.Code)
	}
	if body := rr.Body.String(); !strings.Contains(body, `"src":"llama-swap"`) || !strings.Contains(body, "process is not ready") {
		t.Errorf("before start: expected llama-swap error envelope, got %q", body)
	}

	runErr := runAsync(t, p)
	if got := p.State(); got != StateReady {
		t.Errorf("after Run: expected state %s, got %s", StateReady, got)
	}

	rr = httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("after Run: expected 200, got %d", rr.Code)
	}
	if body := rr.Body.String(); body != "hello" {
		t.Errorf("expected body %q, got %q", "hello", body)
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	if got := p.State(); got != StateStopped {
		t.Errorf("after Stop: expected state %s, got %s", StateStopped, got)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run() after Stop: expected nil, got %v", err)
		}
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after Stop")
	}

	// after stop: handler cleared
	rr = httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("after stop: expected 503, got %d", rr.Code)
	}
	if body := rr.Body.String(); !strings.Contains(body, `"src":"llama-swap"`) || !strings.Contains(body, "process is not ready") {
		t.Errorf("after stop: expected llama-swap error envelope, got %q", body)
	}
}

func TestProcessCommand_Run_Idempotent(t *testing.T) {
	skipIfNoSimpleResponder(t)

	cmd, port := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	runErr := runAsync(t, p)

	if err := p.Run(testStartTimeout); err == nil {
		t.Error("second Run() while running: expected error, got nil")
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	select {
	case <-runErr:
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after Stop")
	}
}

func TestProcessCommand_Stop_Idempotent(t *testing.T) {
	skipIfNoSimpleResponder(t)

	cmd, port := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() before Run(): %v", err)
	}

	runErr := runAsync(t, p)

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("first Stop() error: %v", err)
	}
	select {
	case <-runErr:
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after Stop")
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("second Stop() error: %v", err)
	}
}

// TestProcessCommand_StopCancelsRun verifies that a Stop sent while Run is
// executing its health-check loop returns ErrAbort to the Run caller.
//
// A blocking mock HTTP server is used as the proxy so the test can deterministically
// know when doStart is inside the health-check loop before issuing Stop.
func TestProcessCommand_StopCancelsRun(t *testing.T) {
	skipIfNoSimpleResponder(t)

	healthCheckStarted := make(chan struct{}, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Signal that a health check is in-flight, then block until the client
		// cancels (which happens when Stop cancels the start context).
		select {
		case healthCheckStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		http.Error(w, "mock cancelled", http.StatusServiceUnavailable)
	}))
	defer mock.Close()

	// simple-responder is the real process; health checks go to the blocking mock.
	cmd, _ := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 30,
	})

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- p.Run(testStartTimeout)
	}()

	// Block until doStart is actually performing a health check, guaranteeing
	// that Run is in-flight when Stop is called.
	<-healthCheckStarted

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}

	if err := <-runErrCh; !errors.Is(err, ErrStartAborted) {
		t.Errorf("expected ErrStartAborted from Run, got %v", err)
	}
}

// TestProcessCommand_ParentCtxCancelDuringStart verifies that cancelling the
// parent context while doStart is health-checking causes the process to
// transition to StateShutdown promptly, not wait for the health-check timeout.
//
// This is the config-reload race: Stop() returns early when parentCtx is
// already done and never writes to stopCh, so without a parentCtx.Done()
// case in the inner select, the process would keep loading indefinitely.
func TestProcessCommand_ParentCtxCancelDuringStart(t *testing.T) {
	skipIfNoSimpleResponder(t)

	healthCheckStarted := make(chan struct{}, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case healthCheckStarted <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		http.Error(w, "mock cancelled", http.StatusServiceUnavailable)
	}))
	defer mock.Close()

	parentCtx, cancelParent := context.WithCancel(context.Background())
	logger := logmon.NewWriter(io.Discard)
	cmd, _ := simpleResponderCmd(t, "-silent")
	p, err := New(parentCtx, t.Name(), config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 60,
	}, logger, logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	runErrCh := make(chan error, 1)
	go func() { runErrCh <- p.Run(60 * time.Second) }()

	<-healthCheckStarted

	// Cancel parent context to simulate a config reload tearing down the old server.
	cancelParent()

	select {
	case err := <-runErrCh:
		if !strings.Contains(err.Error(), "shutdown") {
			t.Errorf("Run error = %v, want shutdown error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("process did not shut down within 5s after parent context cancel during start")
	}

	// Run() may return before the run() goroutine writes StateShutdown;
	// poll briefly to avoid a spurious race in the assertion.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.State() == StateShutdown {
			break
		}
		time.Sleep(testPollInterval)
	}
	if got := p.State(); got != StateShutdown {
		t.Errorf("after cancel: expected StateShutdown, got %s", got)
	}
}

// TestProcessCommand_RunStopCycle runs several sequential start/stop pairs on
// fresh processes to confirm they are reusable.
func TestProcessCommand_RunStopCycle(t *testing.T) {
	skipIfNoSimpleResponder(t)

	for i := range 3 {
		cmd, port := simpleResponderCmd(t, "-silent")
		p := newProcessCommand(t, config.ModelConfig{
			Cmd:                cmd,
			Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
			CheckEndpoint:      "/health",
			HealthCheckTimeout: 10,
		})

		runErr := runAsync(t, p)

		req := httptest.NewRequest("GET", "/health", nil)
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("cycle %d: expected 200 from /health, got %d", i, rr.Code)
		}

		if err := p.Stop(testStopTimeout); err != nil {
			t.Fatalf("cycle %d Stop() error: %v", i, err)
		}
		select {
		case <-runErr:
		case <-time.After(testReturnTimeout):
			t.Fatalf("cycle %d: Run() did not return after Stop", i)
		}
	}
}

// TestProcessCommand_StripsUpstreamCORSHeaders is the model-proxy half of the
// issue #85 regression. llama-server sets its own Access-Control-Allow-Origin
// on every response, and httputil.ReverseProxy adds upstream headers rather
// than replacing them, so llama-swap's CORS middleware and the upstream would
// both contribute a value. Clients that fold repeated headers then see the
// illegal "*, " and drop the request. The proxy must forward none of them.
func TestProcessCommand_StripsUpstreamCORSHeaders(t *testing.T) {
	skipIfNoSimpleResponder(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Mimic llama-server: echo whatever Origin arrived, so the header is
		// present-but-empty when the client sent none.
		w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	t.Cleanup(upstream.Close)

	cmd, _ := simpleResponderCmd(t, "-silent")
	p, err := New(context.Background(), t.Name(), config.ModelConfig{
		Cmd:                cmd,
		Proxy:              upstream.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	}, logmon.NewWriter(io.Discard), logmon.NewWriter(io.Discard))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	_ = runAsync(t, p)

	for _, origin := range []string{"", "http://example.com"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("Origin=%q: status=%d want 200", origin, w.Code)
		}
		for name := range w.Header() {
			if strings.HasPrefix(http.CanonicalHeaderKey(name), "Access-Control-") {
				t.Errorf("Origin=%q: upstream %s=%q was copied through; it must be stripped",
					origin, name, w.Header().Values(name))
			}
		}
		if got := w.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("Origin=%q: Content-Type=%q, unrelated headers must be untouched", origin, got)
		}
	}
}

// TestProcessCommand_ReverseProxyPanicIsRecovered drives the full proxy path:
// the upstream responds healthy on /health (so Run completes), then on the
// actual proxied request it hijacks the connection and closes it mid-body.
// That upstream EOF makes httputil.ReverseProxy.copyResponse return an error,
// which panics with http.ErrAbortHandler — the wrapped handlerFn must recover
// and log the disconnect.
//
// Requests are issued through an httptest.NewServer wrapping the process so
// the panic actually fires (httputil only panics on copy errors when the
// request carries http.ServerContextKey, which a real server sets).
//
// see: https://github.com/golang/go/issues/23643
func TestProcessCommand_ReverseProxyPanicIsRecovered(t *testing.T) {
	skipIfNoSimpleResponder(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Send a Content-Length that promises 100 bytes, deliver only a few,
		// then slam the connection shut. The reverse proxy will see EOF
		// before the body is fully copied and panic with ErrAbortHandler.
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("upstream: hijack not supported")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("upstream: hijack: %v", err)
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: text/plain\r\n\r\npartial"))
		_ = conn.Close()
	}))
	t.Cleanup(upstream.Close)

	// Capture proxy log output so we can assert the recover message was
	// emitted by handlerFn.
	logBuf := &syncBuffer{}
	proxyLogger := logmon.NewWriter(logBuf)
	procLogger := logmon.NewWriter(io.Discard)

	cmd, _ := simpleResponderCmd(t, "-silent")
	p, err := New(context.Background(), t.Name(), config.ModelConfig{
		Cmd:                cmd,
		Proxy:              upstream.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	}, procLogger, proxyLogger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	_ = runAsync(t, p)

	// Wrap p in an httptest server so requests get http.ServerContextKey
	// automatically — that is what makes httputil.ReverseProxy raise the panic.
	front := httptest.NewServer(p)
	t.Cleanup(front.Close)

	resp, err := http.Get(front.URL + "/disconnect")
	if err == nil {
		resp.Body.Close()
	}

	const want = "recovered from upstream disconnection"
	deadline := time.Now().Add(testReturnTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(logBuf.String(), want) {
			return
		}
		time.Sleep(testLogPollInterval)
	}
	t.Errorf("expected proxy log to contain %q; got:\n%s", want, logBuf.String())
}

// syncBuffer is a concurrent-safe bytes.Buffer for capturing logmon output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestProcessCommand_TTL_StopsAfterIdle verifies that a process with a TTL
// automatically stops itself after the idle timeout has elapsed following its
// last request.
func TestProcessCommand_TTL_StopsAfterIdle(t *testing.T) {
	skipIfNoSimpleResponder(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(mock.Close)

	cmd, _ := simpleResponderCmd(t, "-silent")

	cfg := config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		UnloadAfter:        1, // 1-second TTL
	}
	if runtime.GOOS == "windows" {
		cfg.CmdStop = "taskkill /f /t /pid ${PID}"
	}

	p := newProcessCommand(t, cfg)

	runErr := runAsync(t, p)
	defer func() {
		if p.State() == StateReady {
			p.Stop(testStopTimeout)
		}
	}()

	if got := p.State(); got != StateReady {
		t.Fatalf("expected StateReady, got %s", got)
	}

	// Make one request to prime the last-use timestamp.
	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("expected 200 after request, got %d", rr.Code)
	}

	// Wait for the TTL goroutine to fire and the process to fully stop.
	// Poll for StateStopped directly to avoid racing the StateStopping
	// intermediate state that sits between StateReady and StateStopped.
	deadline := time.Now().Add(5 * time.Second)
	for p.State() != StateStopped && time.Now().Before(deadline) {
		time.Sleep(testPollInterval)
	}

	if got := p.State(); got != StateStopped {
		t.Fatalf("TTL did not stop process; state is %s (expected %s)", got, StateStopped)
	}

	// Run() should have returned nil (clean stop from TTL).
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Run() after TTL stop: expected nil, got %v", err)
		}
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after TTL-induced stop")
	}
}

// TestProcessCommand_TTL_ResetsOnRequest verifies that inflight requests
// prevent the TTL goroutine from stopping the process, and that the TTL timer
// resets after each request completes.
func TestProcessCommand_TTL_ResetsOnRequest(t *testing.T) {
	skipIfNoSimpleResponder(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(mock.Close)

	cmd, _ := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		UnloadAfter:        1, // 1-second TTL
	})

	runErr := runAsync(t, p)
	defer func() {
		if p.State() == StateReady {
			p.Stop(testStopTimeout)
		}
	}()

	// Keep sending requests for 1.5s — past the 1s TTL — and verify
	// the process never stops while traffic is flowing.
	stopAt := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(stopAt) {
		req := httptest.NewRequest("GET", "/", nil)
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("expected 200, got %d", rr.Code)
		}
		if p.State() != StateReady {
			t.Fatalf("process was stopped during active traffic (state=%s)", p.State())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := p.State(); got != StateReady {
		t.Fatalf("expected StateReady while traffic was active, got %s", got)
	}

	// Now stop manually to clean up.
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	select {
	case <-runErr:
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after Stop")
	}
}

func TestProcessCommand_TTL_IgnoresWebsocket(t *testing.T) {
	skipIfNoSimpleResponder(t)

	websocketStarted := make(chan struct{})
	releaseWebsocket := make(chan struct{})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the websocket upgrade blocks until released. Startup probes
		// (the /health check and the /props reasoning-budget probe) must be
		// answered immediately — otherwise they would trip the block-until-
		// released dance and deadlock the server's Close on shutdown.
		if !swaputil.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusOK)
			return
		}
		close(websocketStarted)
		<-releaseWebsocket
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(mock.Close)

	cmd, _ := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		UnloadAfter:        1,
		UnloadTimeout:      1,
		Compat:             config.CompatConfig{IgnoreWebsockets: true},
	})
	runErr := runAsync(t, p)

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		r := httptest.NewRequest(http.MethodGet, "/socket", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		p.ServeHTTP(httptest.NewRecorder(), r)
	}()

	select {
	case <-websocketStarted:
	case <-time.After(testReturnTimeout):
		t.Fatal("websocket request did not reach upstream")
	}
	waitForState(t, p, StateStopped)
	select {
	case <-requestDone:
		t.Fatal("websocket request completed before it was released")
	default:
	}

	close(releaseWebsocket)
	select {
	case <-requestDone:
	case <-time.After(testReturnTimeout):
		t.Fatal("websocket request did not finish after release")
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run() after TTL stop: %v", err)
		}
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after TTL stop")
	}
}

// TestProcessCommand_TTL_ZeroDisables verifies that UnloadAfter=0 does not
// spawn a TTL goroutine — the process stays ready until explicitly stopped.
func TestProcessCommand_TTL_ZeroDisables(t *testing.T) {
	skipIfNoSimpleResponder(t)

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(mock.Close)

	cmd, _ := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              mock.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		UnloadAfter:        0, // disabled
	})

	runErr := runAsync(t, p)
	defer func() {
		if p.State() == StateReady {
			p.Stop(testStopTimeout)
		}
	}()

	if got := p.State(); got != StateReady {
		t.Fatalf("expected StateReady, got %s", got)
	}

	req := httptest.NewRequest("GET", "/", nil)
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("expected 200 after request, got %d", rr.Code)
	}

	// No TTL goroutine is spawned when UnloadAfter=0, so a brief sleep is
	// enough to confirm the process remains ready.
	time.Sleep(100 * time.Millisecond)

	if got := p.State(); got != StateReady {
		t.Fatalf("process was stopped unexpectedly (state=%s) with TTL=0", got)
	}

	// Cleanly stop.
	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
	select {
	case <-runErr:
	case <-time.After(testReturnTimeout):
		t.Fatal("Run() did not return after Stop")
	}
}

// TestProcessCommand_ConcurrentRunStop launches many concurrent run/stop racing
// pairs to exercise the race detector and verify no deadlocks occur.
func TestProcessCommand_ConcurrentRunStop(t *testing.T) {
	skipIfNoSimpleResponder(t)

	for range 10 {
		cmd, port := simpleResponderCmd(t, "-silent")
		cfg := config.ModelConfig{
			Cmd:                cmd,
			Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
			CheckEndpoint:      "/health",
			HealthCheckTimeout: 10,
		}

		if runtime.GOOS == "windows" {
			cfg.CmdStop = "taskkill /f /t /pid ${PID}"
		}

		p := newProcessCommand(t, cfg)

		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			p.Run(testStartTimeout) //nolint: errcheck — one goroutine wins the race
		}()
		go func() {
			p.Stop(testStopTimeout) //nolint: errcheck
		}()

		// Backstop: the racing Stop may have arrived before Run got on the
		// channel (making it a no-op), so keep stopping until Run unblocks.
		deadline := time.After(testStartTimeout)
		for done := false; !done; {
			select {
			case <-runDone:
				done = true
			case <-deadline:
				t.Fatal("Run did not return")
			case <-time.After(testPollInterval):
				p.Stop(testStopTimeout) //nolint: errcheck
			}
		}
	}
}

func TestProcessCommand_PrematureExitSurfacesOutput(t *testing.T) {
	skipIfNoSimpleResponder(t)

	// An undefined flag makes simple-responder (a Go flag program) print an error
	// to stderr and exit before it becomes ready, mirroring a real upstream server
	// rejecting a bad argument.
	cmd, port := simpleResponderCmd(t, "-nonexistent-flag")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	err := p.Run(testStartTimeout)
	if err == nil {
		t.Fatal("expected Run() to fail for a process that exits prematurely")
	}
	if !strings.Contains(err.Error(), "exited prematurely") {
		t.Errorf("expected a premature-exit error, got: %v", err)
	}
	// The captured upstream output must be surfaced so the real cause is visible.
	if !strings.Contains(err.Error(), "nonexistent-flag") {
		t.Errorf("expected error to include upstream output, got: %v", err)
	}
}

func TestProcessCommand_ResolveAbortGrace(t *testing.T) {
	cases := []struct {
		name          string
		unloadTimeout int
		stopTimeout   time.Duration // negative means unset (e.g. health-check timeout)
		want          time.Duration
	}{
		{
			name:          "explicit stop timeout shorter than default",
			unloadTimeout: 30,
			stopTimeout:   200 * time.Millisecond,
			want:          200 * time.Millisecond,
		},
		{
			name:          "explicit stop timeout longer than default",
			unloadTimeout: 10,
			stopTimeout:   30 * time.Second,
			want:          30 * time.Second,
		},
		{
			name:          "explicit zero stop timeout",
			unloadTimeout: 30,
			stopTimeout:   0,
			want:          0,
		},
		{
			name:          "fallback uses unloadTimeout when larger than default",
			unloadTimeout: 25,
			stopTimeout:   -1,
			want:          25 * time.Second,
		},
		{
			name:          "fallback floors at default when unloadTimeout is smaller",
			unloadTimeout: 2,
			stopTimeout:   -1,
			want:          defaultAbortGraceTimeout,
		},
		{
			name:          "fallback uses default when unloadTimeout is unset",
			unloadTimeout: 0,
			stopTimeout:   -1,
			want:          defaultAbortGraceTimeout,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &ProcessCommand{config: config.ModelConfig{UnloadTimeout: tc.unloadTimeout}}
			var abortGrace atomic.Int64
			abortGrace.Store(int64(tc.stopTimeout))
			if got := p.resolveAbortGrace(&abortGrace); got != tc.want {
				t.Errorf("resolveAbortGrace() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProcessCommand_DisablePassthroughAuth(t *testing.T) {
	skipIfNoSimpleResponder(t)

	for _, disable := range []bool{false, true} {
		t.Run(fmt.Sprintf("disable=%v", disable), func(t *testing.T) {
			var got http.Header
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/health" {
					got = r.Header.Clone()
				}
			}))
			t.Cleanup(upstream.Close)

			cmd, _ := simpleResponderCmd(t, "-silent")
			p, err := New(context.Background(), t.Name(), config.ModelConfig{
				Cmd:                    cmd,
				Proxy:                  upstream.URL,
				CheckEndpoint:          "/health",
				HealthCheckTimeout:     10,
				DisablePassthroughAuth: disable,
			}, logmon.NewWriter(io.Discard), logmon.NewWriter(io.Discard))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { p.Stop(testStopTimeout) })
			_ = runAsync(t, p)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer client-key")
			req.Header.Set("x-api-key", "client-key")
			p.ServeHTTP(httptest.NewRecorder(), req)

			if got == nil {
				t.Fatal("upstream never received a proxied request; cannot judge header stripping")
			}
			wantAuth, wantKey := "Bearer client-key", "client-key"
			if disable {
				wantAuth, wantKey = "", ""
			}
			if v := got.Get("Authorization"); v != wantAuth {
				t.Errorf("Authorization=%q want %q", v, wantAuth)
			}
			if v := got.Get("x-api-key"); v != wantKey {
				t.Errorf("x-api-key=%q want %q", v, wantKey)
			}
		})
	}
}

func TestProcessCommand_DisabledModel(t *testing.T) {
	cmd, _ := simpleResponderCmd(t, "-silent")
	p, err := New(context.Background(), t.Name(), config.ModelConfig{
		Cmd:                cmd,
		Proxy:              "http://127.0.0.1:1",
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
		Disabled:           true,
	}, logmon.NewWriter(io.Discard), logmon.NewWriter(io.Discard))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { p.Stop(testStopTimeout) })

	if got := p.State(); got != StateDisabled {
		t.Fatalf("initial state = %s, want %s", got, StateDisabled)
	}

	// A disabled model refuses to start.
	if err := p.Run(2 * time.Second); err == nil || !strings.Contains(err.Error(), "is disabled") {
		t.Fatalf("Run err = %v, want a disabled-model error", err)
	}
	if got := p.State(); got != StateDisabled {
		t.Fatalf("state after Run = %s, want %s", got, StateDisabled)
	}

	// Requests are refused with 403.
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	if w.Code != http.StatusForbidden {
		t.Errorf("ServeHTTP status = %d, want 403", w.Code)
	}
	if !strings.Contains(w.Body.String(), "model is disabled") {
		t.Errorf("body = %q, want the disabled message", w.Body.String())
	}
}
