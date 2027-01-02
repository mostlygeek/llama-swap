package process

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/capcompat"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/event"
	"github.com/mostlygeek/llama-swap/internal/hint"
)

// fakeVLLM answers the health check and /v1/models the way vLLM does, so
// detection identifies it from owned_by.
func fakeVLLM(t *testing.T, modelName string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"object":"list","data":[{"id":%q,"object":"model","owned_by":"vllm","max_model_len":8192}]}`, modelName)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func waitDetected(t *testing.T, ch <-chan capcompat.DetectedEvent) capcompat.DetectedEvent {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no DetectedEvent")
		return capcompat.DetectedEvent{}
	}
}

func TestProcessCommand_ProbeKeepAlive(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%t", disabled), func(t *testing.T) {
			peers := make(chan string, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Close != disabled {
					t.Errorf("%s: Close = %t, want %t", r.URL.Path, r.Close, disabled)
				}
				select {
				case peers <- r.RemoteAddr:
				default:
					t.Errorf("unexpected extra probe: %s", r.URL.Path)
				}
				switch r.URL.Path {
				case "/v1/models":
					fmt.Fprint(w, `{"data":[{"id":"m","owned_by":"llamacpp"}]}`)
				case "/props":
					fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			p := newProcessCommand(t, config.ModelConfig{Proxy: upstream.URL, DisableKeepAlives: disabled})
			p.detectUpstream(t.Context(), false)
			if info := p.detected.Load(); info == nil || info.Upstream != hint.LlamaServer {
				t.Fatalf("detection failed: %+v", info)
			}
			if len(peers) != 2 {
				t.Fatalf("got %d probe requests, want 2", len(peers))
			}
			listPeer, propsPeer := <-peers, <-peers
			if reused := listPeer == propsPeer; reused == disabled {
				t.Errorf("probe connection reused = %t, want %t", reused, !disabled)
			}
		})
	}
}

func TestProcessCommand_DetectsUpstreamBeforeReady(t *testing.T) {
	skipIfNoSimpleResponder(t)

	got := make(chan capcompat.DetectedEvent, 4)
	cancel := event.On(func(e capcompat.DetectedEvent) {
		if e.ModelID == t.Name() {
			got <- e
		}
	})
	defer cancel()

	// The command only has to stay running; requests go to the fake upstream.
	cmd, _ := simpleResponderCmd(t, "-silent")
	upstream := fakeVLLM(t, t.Name())
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              upstream.URL,
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})

	runErr := runAsync(t, p)
	// Detection runs before the process is marked ready, so the upstream is
	// known as soon as it serves.
	if u := p.Status().Upstream; u != hint.VLLM {
		t.Errorf("Status().Upstream = %q, want vllm", u)
	}
	e := waitDetected(t, got)
	if e.Err != nil || e.Info.Upstream != hint.VLLM {
		t.Errorf("event = %+v, want vllm without error", e)
	}
	if e.Key == "" {
		t.Error("event has no capability key")
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-runErr
	if u := p.Status().Upstream; u != hint.Unknown {
		t.Errorf("stopped Status().Upstream = %q, want unknown", u)
	}
}

func TestProcessCommand_DetectsUpstreamWithoutHealthCheck(t *testing.T) {
	skipIfNoSimpleResponder(t)

	got := make(chan capcompat.DetectedEvent, 4)
	cancel := event.On(func(e capcompat.DetectedEvent) {
		if e.ModelID == t.Name() {
			got <- e
		}
	})
	defer cancel()

	cmd, _ := simpleResponderCmd(t, "-silent")
	upstream := fakeVLLM(t, t.Name())
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:           cmd,
		Proxy:         upstream.URL,
		CheckEndpoint: "none",
	})

	runErr := runAsync(t, p)
	e := waitDetected(t, got)
	if e.Err != nil || e.Info.Upstream != hint.VLLM {
		t.Errorf("event = %+v, want vllm without error", e)
	}
	if u := p.Status().Upstream; u != hint.VLLM {
		t.Errorf("Status().Upstream = %q, want vllm", u)
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-runErr
}

func TestProcessCommand_DetectionFailureStillEmits(t *testing.T) {
	skipIfNoSimpleResponder(t)

	got := make(chan capcompat.DetectedEvent, 4)
	cancel := event.On(func(e capcompat.DetectedEvent) {
		if e.ModelID == t.Name() {
			got <- e
		}
	})
	defer cancel()

	// simple-responder has no /v1/models, so detection fails but the model
	// still becomes ready.
	cmd, port := simpleResponderCmd(t, "-silent")
	p := newProcessCommand(t, config.ModelConfig{
		Cmd:                cmd,
		Proxy:              fmt.Sprintf("http://127.0.0.1:%d", port),
		CheckEndpoint:      "/health",
		HealthCheckTimeout: 10,
	})

	runErr := runAsync(t, p)
	e := waitDetected(t, got)
	if e.Err == nil {
		t.Errorf("event = %+v, want a detection error", e)
	}
	if u := p.Status().Upstream; u != hint.Unknown {
		t.Errorf("Status().Upstream = %q, want unknown", u)
	}

	if err := p.Stop(testStopTimeout); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-runErr
}

func TestProcessCommand_IdentifyWithoutDiscovery(t *testing.T) {
	skipIfNoSimpleResponder(t)
	for _, endpoint := range []string{"/ready", "none"} {
		t.Run(endpoint, func(t *testing.T) {
			var lists, props atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ready":
					w.WriteHeader(http.StatusOK)
				case "/v1/models":
					lists.Add(1)
					fmt.Fprint(w, `{"data":[{"id":"m","owned_by":"llamacpp"}]}`)
				case "/props":
					props.Add(1)
					fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			cmd, _ := simpleResponderCmd(t, "-silent")
			p := newProcessCommand(t, config.ModelConfig{
				Cmd: cmd, Proxy: upstream.URL, CheckEndpoint: endpoint, HealthCheckTimeout: 10,
				Capabilities: config.ModelCapConfig{DisableAuto: true},
			})
			runErr := runAsync(t, p)
			defer func() {
				if err := p.Stop(testStopTimeout); err != nil {
					t.Fatalf("Stop: %v", err)
				}
				<-runErr
			}()

			// With no health check, detection runs alongside serving.
			if endpoint == "none" {
				until := time.Now().Add(3 * time.Second)
				for p.Status().Upstream == hint.Unknown && time.Now().Before(until) {
					time.Sleep(10 * time.Millisecond)
				}
			}
			if u := p.Status().Upstream; u != hint.LlamaServer {
				t.Errorf("upstream = %q, want llama-server for usage parsing", u)
			}
			if lists.Load() != 1 || props.Load() != 0 {
				t.Errorf("requests: /v1/models=%d /props=%d, want 1 and 0", lists.Load(), props.Load())
			}
		})
	}
}
