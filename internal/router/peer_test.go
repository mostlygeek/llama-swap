package router

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/hint"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
	"github.com/tailscale/tailcat"
)

var testLogger = logmon.NewWriter(os.Stdout)

func init() {
	testLogger.SetLogLevel(logmon.LevelWarn)
}

func TestNewPeer_EmptyPeers(t *testing.T) {
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if pr == nil {
		t.Fatal("expected non-nil Peer")
	}
	if len(peerRoutes(pr)) != 0 {
		t.Fatalf("expected empty peers map, got %d entries", len(peerRoutes(pr)))
	}
}

func TestNewPeer_SinglePeer(t *testing.T) {
	proxyURL, _ := url.Parse("http://peer1.example.com:8080")
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    "http://peer1.example.com:8080",
			ProxyURL: proxyURL,
			ApiKey:   "test-key",
			Models:   []string{"model-a", "model-b"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if len(peerRoutes(pr)) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(peerRoutes(pr)))
	}
	if _, ok := peerRoutes(pr)["model-a"]; !ok {
		t.Error("expected model-a to be mapped")
	}
	if _, ok := peerRoutes(pr)["model-b"]; !ok {
		t.Error("expected model-b to be mapped")
	}
	if _, ok := peerRoutes(pr)["peer1/model-a"]; !ok {
		t.Error("expected peer1/model-a to be mapped")
	}
	if _, ok := peerRoutes(pr)["peer1/model-b"]; !ok {
		t.Error("expected peer1/model-b to be mapped")
	}
	if _, ok := peerRoutes(pr)["model-c"]; ok {
		t.Error("expected model-c to not be mapped")
	}
}

func TestNewPeer_MultiplePeers(t *testing.T) {
	proxyURL1, _ := url.Parse("http://peer1.example.com:8080")
	proxyURL2, _ := url.Parse("http://peer2.example.com:8080")
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    "http://peer1.example.com:8080",
			ProxyURL: proxyURL1,
			Models:   []string{"model-a", "model-b"},
		},
		"peer2": config.PeerConfig{
			Proxy:    "http://peer2.example.com:8080",
			ProxyURL: proxyURL2,
			Models:   []string{"model-c", "model-d"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if len(peerRoutes(pr)) != 8 {
		t.Fatalf("expected 8 entries, got %d", len(peerRoutes(pr)))
	}
	for _, m := range []string{"model-a", "model-b", "model-c", "model-d"} {
		if _, ok := peerRoutes(pr)[m]; !ok {
			t.Errorf("expected %s to be mapped", m)
		}
	}
	for _, m := range []string{"peer1/model-a", "peer1/model-b", "peer2/model-c", "peer2/model-d"} {
		if _, ok := peerRoutes(pr)[m]; !ok {
			t.Errorf("expected %s to be mapped", m)
		}
	}
}

func TestNewPeer_MembersIncludePeersWithoutModels(t *testing.T) {
	proxyURL, _ := url.Parse("http://peer.example.com:8080")
	peers := config.PeerDictionaryConfig{
		"modeled-peer": {
			ProxyURL: proxyURL,
			Models:   []string{"model-a"},
		},
		"empty-peer": {
			ProxyURL: proxyURL,
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.members) != 2 {
		t.Fatalf("expected 2 members, got %d", len(pr.members))
	}
	if pr.members[0].peerID != "empty-peer" || pr.members[1].peerID != "modeled-peer" {
		t.Fatalf("members = [%s, %s], want sorted peer order", pr.members[0].peerID, pr.members[1].peerID)
	}
}

func TestNewPeer_DuplicateModel(t *testing.T) {
	proxyURL1, _ := url.Parse("http://peer1.example.com:8080")
	proxyURL2, _ := url.Parse("http://peer2.example.com:8080")
	peers := config.PeerDictionaryConfig{
		"alpha-peer": config.PeerConfig{
			Proxy:    "http://peer1.example.com:8080",
			ProxyURL: proxyURL1,
			Models:   []string{"duplicate-model"},
		},
		"beta-peer": config.PeerConfig{
			Proxy:    "http://peer2.example.com:8080",
			ProxyURL: proxyURL2,
			Models:   []string{"duplicate-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if len(peerRoutes(pr)) != 2 {
		t.Fatalf("expected 2 qualified entries for duplicate model, got %d", len(peerRoutes(pr)))
	}
	if _, ok := peerRoutes(pr)["duplicate-model"]; ok {
		t.Error("duplicate bare model should not be mapped")
	}
	if _, ok := peerRoutes(pr)["alpha-peer/duplicate-model"]; !ok {
		t.Error("expected alpha-peer/duplicate-model to be mapped")
	}
	if _, ok := peerRoutes(pr)["beta-peer/duplicate-model"]; !ok {
		t.Error("expected beta-peer/duplicate-model to be mapped")
	}
}

func TestNewPeer_FQNPrecedesCollidingBareModel(t *testing.T) {
	proxyURL, _ := url.Parse("http://peer.example.com")
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"p1": {
			ProxyURL: proxyURL,
			Models:   []string{"model"},
		},
		"p2": {
			ProxyURL: proxyURL,
			Models:   []string{"p1/model"},
		},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	if got := peerRoutes(pr)["p1/model"]; got == nil || got.member.peerID != "p1" || got.modelID != "model" {
		t.Fatalf("p1/model route = %#v, want p1 model", got)
	}
	if got := peerRoutes(pr)["p2/p1/model"]; got == nil || got.member.peerID != "p2" || got.modelID != "p1/model" {
		t.Fatalf("p2/p1/model route = %#v, want p2 p1/model", got)
	}
}

func TestPeer_ServeHTTP_QualifiedModelRewritten(t *testing.T) {
	var upstreamModel string
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := swaputil.ExtractModel(r)
		if err != nil {
			t.Errorf("ExtractModel: %v", err)
		} else {
			upstreamModel = data
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"strix": {
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"Q3.6-27B-MTP"},
		},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/chat/completions",
		strings.NewReader(`{"model":"strix/Q3.6-27B-MTP","prompt":"hello"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if upstreamModel != "Q3.6-27B-MTP" {
		t.Fatalf("upstream model = %q, want Q3.6-27B-MTP", upstreamModel)
	}
}

func TestPeer_ServeHTTP_Success(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("response from peer"))
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d", w.Code)
	}
	if w.Body.String() != "response from peer" {
		t.Errorf("expected 'response from peer', got %q", w.Body.String())
	}
}

func TestPeer_ServeHTTP_ModelNotFoundInContext(t *testing.T) {
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPeer_ServeHTTP_PeerModelNotFound(t *testing.T) {
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "nonexistent-model", ModelID: "nonexistent-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPeer_ServeHTTP_ApiKeyInjection(t *testing.T) {
	var receivedAuthHeader string
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			ApiKey:   "secret-api-key",
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if receivedAuthHeader != "Bearer secret-api-key" {
		t.Errorf("expected 'Bearer secret-api-key', got %q", receivedAuthHeader)
	}
}

func TestPeer_ServeHTTP_NoApiKey(t *testing.T) {
	var receivedAuthHeader string
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			ApiKey:   "",
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if receivedAuthHeader != "" {
		t.Errorf("expected no auth header, got %q", receivedAuthHeader)
	}
}

func TestPeer_ServeHTTP_HostHeaderSet(t *testing.T) {
	var receivedHost string
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if !strings.HasPrefix(receivedHost, "127.0.0.1:") {
		t.Errorf("expected Host to start with '127.0.0.1:', got %q", receivedHost)
	}
}

func TestPeer_ServeHTTP_SSEHeaderModification(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Header().Get("X-Accel-Buffering") != "no" {
		t.Errorf("expected X-Accel-Buffering=no, got %q", w.Header().Get("X-Accel-Buffering"))
	}
}

// TestPeer_ServeHTTP_StripsUpstreamCORSHeaders covers the peer half of issue
// #85. A peer is another llama-swap that already applied its own CORS policy;
// httputil.ReverseProxy adds rather than replaces headers, so leaving the
// peer's copies in place would send two values that strict clients fold into
// an illegal "*, ". This instance's CORS middleware is the only source.
func TestPeer_ServeHTTP_StripsUpstreamCORSHeaders(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mimic llama-server: echo whatever Origin arrived, so the header is
		// present-but-empty when the client sent none.
		w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("Origin", "http://example.com")
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	for name := range w.Header() {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "Access-Control-") {
			t.Errorf("peer's %s=%q was copied through; it must be stripped", name, w.Header().Values(name))
		}
	}
	// Unrelated upstream headers must still come through.
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type=%q, unrelated headers must be untouched", got)
	}
}

// TestPeer_ServeHTTP_StripsBrowserRequestHeaders covers issue #1214: the
// browser's Origin was forwarded to the peer, and Anthropic rejects any request
// carrying Origin as a direct browser call.
func TestPeer_ServeHTTP_StripsBrowserRequestHeaders(t *testing.T) {
	var got http.Header
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
			ApiKey:   "secret",
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("Origin", "http://example.com")
	req.Header.Set("Referer", "http://example.com/ui/")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Content-Type", "application/json")
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	for _, name := range []string{"Origin", "Referer", "Sec-Fetch-Mode"} {
		if v := got.Values(name); len(v) != 0 {
			t.Errorf("%s=%q reached the peer; it must be stripped", name, v)
		}
	}
	if v := got.Get("Content-Type"); v != "application/json" {
		t.Errorf("Content-Type=%q, unrelated headers must be forwarded", v)
	}
	if v := got.Get("Authorization"); v != "Bearer secret" {
		t.Errorf("Authorization=%q, the peer API key must still be sent", v)
	}
}

func TestPeer_ServeHTTP_ShutdownRejectsNewRequests(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	err = pr.Shutdown(0)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "shutting down") {
		t.Errorf("expected 'shutting down' in body, got %q", w.Body.String())
	}
}

func TestPeer_ServeHTTP_WaitsForInflightDuringShutdown(t *testing.T) {
	started := make(chan struct{})
	released := make(chan struct{})
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-released
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := httptest.NewRecorder()
		pr.ServeHTTP(w, req)
	}()

	<-started

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- pr.Shutdown(500 * time.Millisecond)
	}()

	// Shutdown should be waiting on inflight. If it finished already something is wrong.
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-shutdownDone:
		t.Errorf("shutdown completed before inflight finished: %v", err)
	default:
	}

	close(released)
	wg.Wait()

	select {
	case err := <-shutdownDone:
		if err != nil {
			t.Errorf("shutdown errored after inflight completed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("shutdown did not complete after inflight finished")
	}
}

func TestPeer_ServeHTTP_ShutdownTimeoutCancelsInflight(t *testing.T) {
	started := make(chan struct{})
	released := make(chan struct{})
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-released
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"test-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := httptest.NewRecorder()
		pr.ServeHTTP(w, req)
	}()

	<-started

	err = pr.Shutdown(100 * time.Millisecond)
	if err == nil {
		t.Error("expected timeout error from shutdown")
	}

	close(released)
	wg.Wait()
}

func TestPeer_IdleShutdown(t *testing.T) {
	// A drained local server can pass the peer router a nearly spent
	// budget. No waiter needs scheduling when there are no requests.
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if err := pr.Shutdown(time.Nanosecond); err != nil {
		t.Fatalf("no inflight requests: %v", err)
	}
}

func TestPeer_ShutdownTimeoutBoundsInflightWait(t *testing.T) {
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	if !pr.beginRequest() {
		t.Fatal("expected request admission")
	}
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- pr.Shutdown(50 * time.Millisecond)
	}()

	select {
	case err := <-shutdownDone:
		if err == nil || !strings.Contains(err.Error(), "peer shutdown timed out") {
			t.Fatalf("Shutdown error = %v, want timeout", err)
		}
	case <-time.After(time.Second):
		pr.endRequest()
		t.Fatal("Shutdown remained blocked on an inflight request after its deadline")
	}
	pr.endRequest()
}

type blockedPeerUpgrade struct {
	*httptest.ResponseRecorder
	conn    net.Conn
	started chan struct{}
}

func (w *blockedPeerUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	close(w.started)
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestPeer_ShutdownReleasesUpgrade(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		io.Copy(io.Discard, conn)
	}))
	defer up.Close()
	cfg := loadPeerConfig(t, "peers:\n  worker: {proxy: '"+up.URL+"', models: ['rt']}\n")
	peer, err := NewPeer(cfg, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/realtime?model=worker%2Frt", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "worker/rt", ModelID: "worker/rt"}))
	out, client := net.Pipe()
	defer out.Close()
	defer client.Close()
	w := &blockedPeerUpgrade{httptest.NewRecorder(), out, make(chan struct{})}
	go peer.ServeHTTP(w, req)
	select {
	case <-w.started:
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade not started")
	}
	// The client leaves the handshake unread. Closing only the upstream
	// cannot release a blocked write to this end of the tunnel.
	stopped := make(chan error, 1)
	go func() { stopped <- peer.Shutdown(0) }()
	select {
	case err = <-stopped:
	case <-time.After(time.Second):
		t.Error("shutdown still waiting on the upgraded connection")
		client.Close()
		err = <-stopped
	}
	if err != nil {
		t.Fatal(err)
	}
}
func TestPeer_ShutdownMultiple(t *testing.T) {
	pr, err := NewPeer(config.Config{}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	err = pr.Shutdown(0)
	if err != nil {
		t.Fatal(err)
	}

	err = pr.Shutdown(0)
	if err == nil {
		t.Error("expected error on second shutdown")
	}
	if !strings.Contains(err.Error(), "already in progress") {
		t.Errorf("expected 'already in progress', got %q", err.Error())
	}
}

func TestPeer_ServeHTTP_ModelExtractedFromBody(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"extracted-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	body := strings.NewReader(`{"model":"extracted-model","prompt":"hello"}`)
	req := httptest.NewRequest("POST", "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestPeer_ServeHTTP_ContextOverridesBodyModel(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	peers := config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"context-model"},
		},
		"peer2": config.PeerConfig{
			Proxy:    testServer.URL,
			ProxyURL: proxyURL,
			Models:   []string{"body-model"},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	body := strings.NewReader(`{"model":"body-model","prompt":"hello"}`)
	req := httptest.NewRequest("POST", "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "context-model", ModelID: "context-model"}))
	w := httptest.NewRecorder()

	pr.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestNewPeer_CustomTimeouts(t *testing.T) {
	proxyURL, _ := url.Parse("http://localhost:8080")
	peers := config.PeerDictionaryConfig{
		"test-peer": config.PeerConfig{
			Proxy:    "http://localhost:8080",
			ProxyURL: proxyURL,
			Models:   []string{"model1"},
			Timeouts: config.TimeoutsConfig{
				Connect:        45,
				ResponseHeader: 300,
				TLSHandshake:   15,
				ExpectContinue: 2,
				IdleConn:       120,
			},
		},
	}

	pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	member, ok := peerRoutes(pr)["model1"]
	if !ok {
		t.Fatal("expected model1 to be mapped")
	}

	transport, ok := member.member.reverseProxy.Transport.(*http.Transport)
	if !ok {
		t.Fatal("expected Transport to be *http.Transport")
	}

	if transport.ResponseHeaderTimeout != 300*time.Second {
		t.Errorf("expected ResponseHeaderTimeout=%v, got %v", 300*time.Second, transport.ResponseHeaderTimeout)
	}
	if transport.TLSHandshakeTimeout != 15*time.Second {
		t.Errorf("expected TLSHandshakeTimeout=%v, got %v", 15*time.Second, transport.TLSHandshakeTimeout)
	}
	if transport.ExpectContinueTimeout != 2*time.Second {
		t.Errorf("expected ExpectContinueTimeout=%v, got %v", 2*time.Second, transport.ExpectContinueTimeout)
	}
	if transport.IdleConnTimeout != 120*time.Second {
		t.Errorf("expected IdleConnTimeout=%v, got %v", 120*time.Second, transport.IdleConnTimeout)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Error("expected ForceAttemptHTTP2 to be true")
	}
}

func TestNewPeer_TailcatTransportDisablesEnvironmentProxyAndCleansUp(t *testing.T) {
	private := tailcat.NewPrivateKey()
	private.Public.RegionID = 1
	blob := private.Public.Addr()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models: {}
peers:
  cat:
    proxy: tailcat://` + string(blob) + `
    models: [remote]
`))
	if err != nil {
		t.Fatal(err)
	}
	pr, err := NewPeer(cfg, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	member := peerRoutes(pr)["cat/remote"].member
	if member.tailcat == nil {
		t.Fatal("Tailcat client was not attached")
	}
	if member.transport.Proxy != nil {
		t.Fatal("Tailcat transport must not use environment HTTP proxies")
	}
	if member.reverseProxy.Transport != member.transport {
		t.Fatal("reverse proxy does not use the Tailcat transport")
	}
	if !member.transport.DisableKeepAlives {
		t.Fatal("Tailcat transport must dial each request to detect server restarts")
	}
	if err := pr.Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestPeer_ServeHTTP_SetsPeerHint(t *testing.T) {
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	proxyURL, _ := url.Parse(testServer.URL)
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"peer1": config.PeerConfig{Proxy: testServer.URL, ProxyURL: proxyURL, Models: []string{"test-model"}},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}

	ctx, h := hint.New(context.Background())
	ctx = swaputil.SetContext(ctx, swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"})
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	pr.ServeHTTP(httptest.NewRecorder(), req)

	// A local test server matches no host rule, so the upstream is unknown.
	if h.Route != hint.RoutePeer || h.PeerID != "peer1" || h.Upstream != hint.Unknown {
		t.Errorf("hint = %+v, want peer1 with unknown upstream", *h)
	}
}

func TestNewPeer_UpstreamFromProxyHost(t *testing.T) {
	openai, _ := url.Parse("https://api.openai.com/v1")
	other, _ := url.Parse("http://10.0.0.5:8080")
	pr, err := NewPeer(config.Config{Peers: config.PeerDictionaryConfig{
		"oai":   config.PeerConfig{Proxy: openai.String(), ProxyURL: openai, Models: []string{"gpt"}},
		"other": config.PeerConfig{Proxy: other.String(), ProxyURL: other, Models: []string{"local"}},
	}}, testLogger)
	if err != nil {
		t.Fatal(err)
	}
	if got := peerRoutes(pr)["gpt"].member.upstream; got != hint.OpenAI {
		t.Errorf("oai upstream = %q, want openai", got)
	}
	if got := peerRoutes(pr)["local"].member.upstream; got != hint.Unknown {
		t.Errorf("other upstream = %q, want unknown", got)
	}
}

func TestPeer_ServeHTTP_PassthroughAuth(t *testing.T) {
	tests := []struct {
		name        string
		passthrough bool
		apiKey      string
		wantAuth    string
		wantXAPIKey string
	}{
		{"stripped by default", false, "", "", ""},
		{"stripped then peer key set", false, "peer-key", "Bearer peer-key", "peer-key"},
		{"forwarded when enabled", true, "", "Bearer client-key", "client-key"},
		{"peer key wins when enabled", true, "peer-key", "Bearer peer-key", "peer-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got http.Header
			testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
			}))
			defer testServer.Close()

			proxyURL, _ := url.Parse(testServer.URL)
			peers := config.PeerDictionaryConfig{
				"peer1": config.PeerConfig{
					Proxy:                 testServer.URL,
					ProxyURL:              proxyURL,
					ApiKey:                tt.apiKey,
					EnablePassthroughAuth: tt.passthrough,
					Models:                []string{"test-model"},
				},
			}
			pr, err := NewPeer(config.Config{Peers: peers}, testLogger)
			if err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			req.Header.Set("Authorization", "Bearer client-key")
			req.Header.Set("x-api-key", "client-key")
			*req = *req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: "test-model", ModelID: "test-model"}))
			pr.ServeHTTP(httptest.NewRecorder(), req)

			if v := got.Get("Authorization"); v != tt.wantAuth {
				t.Errorf("Authorization=%q want %q", v, tt.wantAuth)
			}
			if v := got.Get("x-api-key"); v != tt.wantXAPIKey {
				t.Errorf("x-api-key=%q want %q", v, tt.wantXAPIKey)
			}
		})
	}
}
