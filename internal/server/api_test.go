package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/lock"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

func TestServer_HandleListModels(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{
		Models: map[string]config.ModelConfig{
			"visible": {Name: "Visible", Description: "a model"},
			"hidden":  {Unlisted: true},
		},
		Peers: config.PeerDictionaryConfig{
			"peer1": {Models: []string{"remote-model"}},
		},
	}

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Origin", "http://example.com")
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	// The global CORS middleware sets this on every response now, so the
	// listing no longer echoes the request Origin back.
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q want *", got)
	}

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := map[string]bool{}
	for _, m := range resp.Data {
		ids[m.ID] = true
	}
	if !ids["visible"] || !ids["peer1/remote-model"] {
		t.Errorf("missing expected models: %v", ids)
	}
	if ids["hidden"] {
		t.Error("unlisted model should not appear")
	}
}

func TestServer_HandleListModels_PeerNamespaces(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{
		Models: map[string]config.ModelConfig{"shared": {}},
		Peers: config.PeerDictionaryConfig{
			"cuda":  {Models: []string{"shared"}},
			"strix": {Models: []string{"shared"}},
		},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := make(map[string]bool)
	for _, model := range resp.Data {
		ids[model.ID] = true
	}
	for _, id := range []string{"shared", "cuda/shared", "strix/shared"} {
		if !ids[id] {
			t.Errorf("missing model %q from %v", id, ids)
		}
	}
	if len(ids) != 3 {
		t.Errorf("model IDs = %v, want exactly local and two qualified peers", ids)
	}

	statusIDs := make(map[string]bool)
	for _, model := range s.modelStatus() {
		statusIDs[model.Id] = true
	}
	for _, id := range []string{"shared", "cuda/shared", "strix/shared"} {
		if !statusIDs[id] {
			t.Errorf("missing status model %q from %v", id, statusIDs)
		}
	}
}

func TestServer_HandleListModels_Aliases(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{
		IncludeAliasesInList: true,
		Models: map[string]config.ModelConfig{
			"real": {Aliases: []string{"nick"}},
		},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	ids := map[string]bool{}
	for _, m := range resp.Data {
		ids[m.ID] = true
	}
	if !ids["real"] || !ids["nick"] {
		t.Errorf("expected alias entry; got %v", ids)
	}
}

func TestServer_HandleListModels_UnlistedAliases(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{
		IncludeAliasesInList: true,
		Models: map[string]config.ModelConfig{
			"router": {Unlisted: true, Aliases: []string{" router ", "alias-one", "alias-two"}},
			"hidden": {Unlisted: true},
		},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := map[string]bool{}
	for _, m := range resp.Data {
		ids[m.ID] = true
	}
	if ids["router"] || ids["hidden"] {
		t.Errorf("unlisted model should not appear: %v", ids)
	}
	if !ids["alias-one"] || !ids["alias-two"] {
		t.Errorf("unlisted model aliases should appear: %v", ids)
	}
}

func TestServer_HandleListModels_UnlistedAliasesHiddenByDefault(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	s.cfg = config.Config{
		Models: map[string]config.ModelConfig{
			"router": {Unlisted: true, Aliases: []string{"alias-one"}},
		},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Data) != 0 {
		t.Errorf("expected no models, got %+v", resp.Data)
	}
}

func TestServer_HandleListModels_Status(t *testing.T) {
	local := newStubRouter(nil, "")
	local.running = map[string]process.ProcessState{"loaded-model": process.StateReady}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{
		IncludeAliasesInList: true,
		Models: map[string]config.ModelConfig{
			"loaded-model":   {Aliases: []string{"loaded-alias"}},
			"unloaded-model": {},
		},
		Peers: config.PeerDictionaryConfig{
			"peer1": {Models: []string{"remote-model"}},
		},
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	var resp struct {
		Data []modelRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}

	statuses := map[string]string{}
	for _, m := range resp.Data {
		statuses[m.ID], _ = m.Status["value"].(string)
		if m.ID == "peer1/remote-model" && m.Status != nil {
			t.Errorf("peer1/remote-model status = %v, want omitted", m.Status)
		}
	}

	if statuses["loaded-model"] != "loaded" {
		t.Errorf("loaded-model status = %q, want loaded", statuses["loaded-model"])
	}
	if statuses["loaded-alias"] != "loaded" {
		t.Errorf("loaded-alias status = %q, want loaded", statuses["loaded-alias"])
	}
	if statuses["unloaded-model"] != "unloaded" {
		t.Errorf("unloaded-model status = %q, want unloaded", statuses["unloaded-model"])
	}
	if _, ok := statuses["peer1/remote-model"]; !ok {
		t.Errorf("peer1/remote-model missing from list")
	}
}

func TestServer_FindModelInPath(t *testing.T) {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"author":       {},
		"author/model": {},
		"simple":       {},
	}}

	cases := []struct {
		path      string
		wantName  string
		wantRem   string
		wantFound bool
	}{
		{"/simple/v1/chat", "simple", "/v1/chat", true},
		{"/author/model/v1/chat", "author/model", "/v1/chat", true},
		{"/author/model", "author/model", "/", true},
		{"/author/v1/chat", "author", "/v1/chat", true},
		{"/missing/v1", "", "", false},
		{"/", "", "", false},
	}
	for _, c := range cases {
		name, _, rem, found := swaputil.FindModelInPath(cfg, c.path)
		if found != c.wantFound || name != c.wantName || (found && rem != c.wantRem) {
			t.Errorf("FindModelInPath(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.path, name, rem, found, c.wantName, c.wantRem, c.wantFound)
		}
	}
}

func TestServer_HandleUpstream(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "upstream-body")
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{"m1": {}}}

	t.Run("proxies to local", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/v1/chat", nil))
		if w.Code != http.StatusOK || w.Body.String() != "upstream-body" {
			t.Errorf("status=%d body=%q", w.Code, w.Body.String())
		}
	})

	t.Run("redirects bare model path", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1", nil))
		if w.Code != http.StatusMovedPermanently {
			t.Errorf("status = %d, want 301", w.Code)
		}
		if got := w.Header().Get("Location"); got != "./m1/" {
			t.Errorf("Location = %q, want ./m1/", got)
		}
	})

	t.Run("preserves query string", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1?token=abc", nil))
		if got := w.Header().Get("Location"); got != "./m1/?token=abc" {
			t.Errorf("Location = %q, want ./m1/?token=abc", got)
		}
	})

	t.Run("unknown model 404", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/nope/v1", nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})
}

// TestServer_HandleUpstreamRedirect_TrailingSlash covers the bare-model
// trailing-slash redirect for names whose echoed form would break the
// relative Location: slash names (a bare "author/model/" resolves against
// /upstream/author/, doubling the path) and colon aliases (a bare
// "model1:high/" parses as a URL scheme, not a path).
func TestServer_HandleUpstreamRedirect_TrailingSlash(t *testing.T) {
	cfg, err := config.LoadConfigFromReader(strings.NewReader(`
models:
  author/model:
    cmd: echo ${PORT}
  model1:
    cmd: echo ${PORT}
    aliases: [model1:high]
`))
	if err != nil {
		t.Fatal(err)
	}
	s := newTestServerWithConfig(cfg, newStubRouter([]string{"author/model", "model1"}, "ok"), newStubRouter(nil, ""))

	tests := []struct {
		name   string
		method string
		target string
		code   int
		loc    string
	}{
		{"slash name two segments", http.MethodGet, "/upstream/author/model", http.StatusMovedPermanently, "./model/"},
		{"slash name escaped segment", http.MethodGet, "/upstream/author%2Fmodel", http.StatusMovedPermanently, "./author%2Fmodel/"},
		{"colon alias", http.MethodGet, "/upstream/model1:high", http.StatusMovedPermanently, "./model1:high/"},
		{"colon alias non-GET", http.MethodPost, "/upstream/model1:high", http.StatusPermanentRedirect, "./model1:high/"},
		{"colon alias with query", http.MethodGet, "/upstream/model1:high?prompt=hi", http.StatusMovedPermanently, "./model1:high/?prompt=hi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(tt.method, tt.target, nil))
			if w.Code != tt.code {
				t.Errorf("status = %d, want %d", w.Code, tt.code)
			}
			if got := w.Header().Get("Location"); got != tt.loc {
				t.Errorf("Location = %q, want %q", got, tt.loc)
			}
		})
	}
}
func TestProxy_HandleUpstreamPreservesEscapedPath(t *testing.T) {
	tests := []struct {
		name   string
		models []string
		target string
		want   string
	}{
		{
			name:   "encoded slash in resource path",
			models: []string{"m1"},
			target: "/upstream/m1/api/userdata/workflows%2Fexample.json",
			want:   "/api/userdata/workflows%2Fexample.json",
		},
		{
			name:   "multi-segment model name",
			models: []string{"author/model"},
			target: "/upstream/author/model/api/x%2Fy",
			want:   "/api/x%2Fy",
		},
		{
			name:   "encoded separator in multi-segment model name",
			models: []string{"author/model"},
			target: "/upstream/author%2Fmodel/api/x%2Fy",
			want:   "/api/x%2Fy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			local := newStubRouter(tt.models, "")
			var got string
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.EscapedPath()
				w.WriteHeader(http.StatusOK)
			}
			s := newTestServer(local, newStubRouter(nil, ""))
			models := make(map[string]config.ModelConfig, len(tt.models))
			for _, model := range tt.models {
				models[model] = config.ModelConfig{}
			}
			s.cfg = config.Config{Models: models}
			s.routes()

			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tt.target, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%q)", w.Code, w.Body.String())
			}
			if got != tt.want {
				t.Errorf("upstream escaped path = %q, want %q", got, tt.want)
			}
		})
	}
}

func upstreamMetricsServer(t *testing.T, response string) *Server {
	t.Helper()
	cfg := config.Config{Models: map[string]config.ModelConfig{"m1": {}}}
	logs := logmon.NewGroup(io.Discard, true, true, true)
	proxylog := logs.ProxyLogs
	s := &Server{
		cfg:       cfg,
		authHooks: mustAuthHooks(cfg),
		logs:      logs,
		inflight:  newInflightTracker(),
		metrics:   newTestMetricsMonitor(t, proxylog, 10, 0),
		local:     newStubRouter([]string{"m1"}, response),
		peer:      newStubRouter(nil, ""),
	}
	s.locks = lock.New(s.metrics.store.KeyValue())
	s.routes()
	return s
}

func TestServer_HandleUpstream_IgnorePaths(t *testing.T) {
	// Compile a pattern that matches static asset suffixes.
	pattern := regexp.MustCompile(`.*\.(js|json|css|png|gif|jpg|jpeg|txt)$`)

	t.Run("matched path, model not loaded, returns 409", func(t *testing.T) {
		local := newStubRouter([]string{"m1"}, "upstream-body")
		// running is nil/empty: model is not in RunningModels() => not loaded.
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{
			Models: map[string]config.ModelConfig{"m1": {}},
			Upstream: config.UpstreamConfig{
				IgnorePaths: []*regexp.Regexp{pattern},
			},
		}

		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/foo.js", nil))

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d (body=%q)", w.Code, http.StatusConflict, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "not loaded") {
			t.Errorf("body = %q, want it to contain 'not loaded'", w.Body.String())
		}
	})

	t.Run("matched path, model already loaded, serves normally", func(t *testing.T) {
		local := newStubRouter([]string{"m1"}, "upstream-body")
		local.running = map[string]process.ProcessState{"m1": process.StateReady}
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{
			Models: map[string]config.ModelConfig{"m1": {}},
			Upstream: config.UpstreamConfig{
				IgnorePaths: []*regexp.Regexp{pattern},
			},
		}

		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/foo.js", nil))

		if w.Code != http.StatusOK || w.Body.String() != "upstream-body" {
			t.Fatalf("status=%d body=%q, want 200 'upstream-body'", w.Code, w.Body.String())
		}
	})

	t.Run("non-matched path, model not loaded, serves normally", func(t *testing.T) {
		local := newStubRouter([]string{"m1"}, "upstream-body")
		s := newTestServer(local, newStubRouter(nil, ""))
		s.cfg = config.Config{
			Models: map[string]config.ModelConfig{"m1": {}},
			Upstream: config.UpstreamConfig{
				IgnorePaths: []*regexp.Regexp{pattern},
			},
		}

		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/v1/chat/completions", nil))

		if w.Code != http.StatusOK || w.Body.String() != "upstream-body" {
			t.Fatalf("status=%d body=%q, want 200 'upstream-body'", w.Code, w.Body.String())
		}
	})

	t.Run("matched path, peer model, serves normally", func(t *testing.T) {
		// Peer routers do not appear via RunningModels on the local router;
		// they should fall through to normal dispatch without 409.
		local := newStubRouter(nil, "")
		peer := newStubRouter([]string{"m1"}, "peer-body")
		s := newTestServer(local, peer)
		s.cfg = config.Config{
			Models: map[string]config.ModelConfig{"m1": {}},
			Upstream: config.UpstreamConfig{
				IgnorePaths: []*regexp.Regexp{pattern},
			},
		}

		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/foo.js", nil))

		if w.Code != http.StatusOK || w.Body.String() != "peer-body" {
			t.Fatalf("status=%d body=%q, want 200 'peer-body'", w.Code, w.Body.String())
		}
	})
}

func TestServer_HandleUpstream_MetricsRecordsSupportedPath(t *testing.T) {
	resp := `{"usage":{"prompt_tokens":3,"completion_tokens":5}}`
	s := upstreamMetricsServer(t, resp)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/upstream/m1/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != resp {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	entries := metricsEntries(t, s.metrics)
	if len(entries) != 1 {
		t.Fatalf("want 1 metrics entry, got %d", len(entries))
	}
	if entries[0].Model != "m1" {
		t.Errorf("model = %q, want m1", entries[0].Model)
	}
	if entries[0].ReqPath != "/v1/chat/completions" {
		t.Errorf("req_path = %q, want /v1/chat/completions", entries[0].ReqPath)
	}
	if entries[0].Tokens.InputTokens != 3 || entries[0].Tokens.OutputTokens != 5 {
		t.Errorf("tokens = %+v, want input=3 output=5", entries[0].Tokens)
	}
}

func TestServer_HandleUpstream_MetricsSkipsUnsupportedPath(t *testing.T) {
	s := upstreamMetricsServer(t, "ok")

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/upstream/m1/probe", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	s.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != "ok" {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if len(metricsEntries(t, s.metrics)) != 0 {
		t.Errorf("want no metrics entries for unsupported path, got %d", len(metricsEntries(t, s.metrics)))
	}
}

func TestServer_HandleUpstream_MetricsSkipsGET(t *testing.T) {
	s := upstreamMetricsServer(t, `{"usage":{}}`)

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/upstream/m1/v1/chat/completions", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	if len(metricsEntries(t, s.metrics)) != 0 {
		t.Errorf("want no metrics entries for GET upstream, got %d", len(metricsEntries(t, s.metrics)))
	}
}

func TestServer_HandleUpstream_InflightTracksSupportedPaths(t *testing.T) {
	for _, tc := range []struct {
		name     string
		method   string
		path     string
		wantPath string
	}{
		{
			name:     "post inference",
			method:   http.MethodPost,
			path:     "/upstream/m1/v1/chat/completions",
			wantPath: "/v1/chat/completions",
		},
		{
			name:     "get model endpoint",
			method:   http.MethodGet,
			path:     "/upstream/m1/props",
			wantPath: "/props",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := newStubRouter([]string{"m1"}, "ok")
			var s *Server
			var during swaputil.InFlightRequestsEvent
			local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
				during = s.inflight.Current()
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("ok"))
			}
			s = upstreamInflightServer(t, local, config.ModelConfig{})

			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`)))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
			}
			if len(during.Requests) != 1 {
				t.Fatalf("inflight during request = %+v, want 1 request", during)
			}
			entry := during.Requests[0]
			if entry.Model != "m1" || entry.Method != tc.method || entry.ReqPath != tc.wantPath {
				t.Errorf("inflight entry = %+v, want model=m1 method=%s path=%s", entry, tc.method, tc.wantPath)
			}
			if got := s.inflight.Current(); len(got.Requests) != 0 {
				t.Errorf("inflight after request = %d, want 0", len(got.Requests))
			}
		})
	}
}

func TestServer_HandleUpstream_InflightSkipsUnsupportedPath(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "ok")
	var s *Server
	var during swaputil.InFlightRequestsEvent
	local.serveHTTP = func(w http.ResponseWriter, r *http.Request) {
		during = s.inflight.Current()
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}
	s = upstreamInflightServer(t, local, config.ModelConfig{})

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/upstream/m1/probe", strings.NewReader(`{}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if len(during.Requests) != 0 {
		t.Fatalf("inflight during unsupported path = %+v, want empty", during)
	}
}

func TestServer_HandleUpstream_InflightIgnoresConfiguredWebsocket(t *testing.T) {
	local := newStubRouter([]string{"m1"}, "ok")
	var s *Server
	var during swaputil.InFlightRequestsEvent
	local.serveHTTP = func(w http.ResponseWriter, _ *http.Request) {
		during = s.inflight.Current()
		w.WriteHeader(http.StatusSwitchingProtocols)
	}
	s = upstreamInflightServer(t, local, config.ModelConfig{
		Compat: config.CompatConfig{IgnoreWebsockets: true},
	})

	req := httptest.NewRequest(http.MethodGet, "/upstream/m1/props", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)

	if len(during.Requests) != 0 {
		t.Fatalf("inflight during ignored websocket = %+v, want empty", during)
	}
}

func upstreamInflightServer(t *testing.T, local *stubRouter, mc config.ModelConfig) *Server {
	t.Helper()
	cfg := config.Config{Models: map[string]config.ModelConfig{"m1": mc}}
	logs := logmon.NewGroup(io.Discard, true, true, true)
	proxylog := logs.ProxyLogs
	s := &Server{
		cfg:       cfg,
		authHooks: mustAuthHooks(cfg),
		logs:      logs,
		inflight:  newInflightTracker(),
		metrics:   newTestMetricsMonitor(t, proxylog, 10, 0),
		local:     local,
		peer:      newStubRouter(nil, ""),
	}
	s.locks = lock.New(s.metrics.store.KeyValue())
	s.routes()
	return s
}

func TestServer_HandleMetrics_Unavailable(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", w.Code)
	}
}

func TestServer_Redirects(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))

	for path, want := range map[string]string{"/": "ui/", "/upstream": "ui/#/models"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusFound {
			t.Errorf("%s: status = %d, want 302", path, w.Code)
		}
		if got := w.Header().Get("Location"); got != want {
			t.Errorf("%s: Location = %q, want %q", path, got, want)
		}
	}
}

func TestServer_HandleListModels_Capabilities(t *testing.T) {
	newServer := func(mc config.ModelConfig) *Server {
		s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
		s.cfg = config.Config{Models: map[string]config.ModelConfig{"m": mc}}
		return s
	}
	getModel := func(t *testing.T, s *Server) modelRecord {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var resp struct {
			Data []modelRecord `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Data) != 1 {
			t.Fatalf("expected 1 model, got %d", len(resp.Data))
		}
		return resp.Data[0]
	}

	t.Run("all_fields", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{
				In:      []string{"text", "image"},
				Out:     []string{"text", "audio"},
				Tools:   true,
				Context: 100000,
			},
		}))
		if m.Architecture == nil {
			t.Fatal("architecture is nil")
		}
		if !anySliceStrEqual(m.Architecture["input_modalities"], []string{"text", "image"}) {
			t.Errorf("input_modalities = %v", m.Architecture["input_modalities"])
		}
		if !anySliceStrEqual(m.Architecture["output_modalities"], []string{"text", "audio"}) {
			t.Errorf("output_modalities = %v", m.Architecture["output_modalities"])
		}
		if m.Architecture["modality"] != "text+image->text+audio" {
			t.Errorf("modality = %v", m.Architecture["modality"])
		}
		if m.Capabilities == nil || m.Capabilities["vision"] != true {
			t.Errorf("vision = %v", m.Capabilities)
		}
		if m.Capabilities["audio_speech"] != true {
			t.Errorf("audio_speech = %v", m.Capabilities["audio_speech"])
		}
		if m.Capabilities["function_calling"] != true {
			t.Errorf("function_calling = %v", m.Capabilities["function_calling"])
		}
		if !stringSliceEqual(m.SupportedParameters, []string{"tools", "tool_choice"}) {
			t.Errorf("supported_parameters = %v", m.SupportedParameters)
		}
		if m.ContextLength != 100000 {
			t.Errorf("context_length = %d", m.ContextLength)
		}
		if m.ContextWindow != 100000 {
			t.Errorf("context_window = %d", m.ContextWindow)
		}
	})

	t.Run("in_only", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text", "image"}},
		}))
		if m.Architecture == nil {
			t.Fatal("architecture is nil")
		}
		if _, ok := m.Architecture["output_modalities"]; ok {
			t.Error("should not have output_modalities")
		}
		if _, ok := m.Architecture["modality"]; ok {
			t.Error("should not have modality")
		}
		if m.Capabilities == nil || m.Capabilities["vision"] != true {
			t.Error("expected vision: true")
		}
		if m.SupportedParameters != nil {
			t.Error("should not have supported_parameters")
		}
		if m.ContextLength != 0 {
			t.Error("should not have context_length")
		}
		if m.ContextWindow != 0 {
			t.Error("should not have context_window")
		}
	})

	t.Run("out_only", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Out: []string{"audio"}},
		}))
		if m.Architecture == nil {
			t.Fatal("architecture is nil")
		}
		if _, ok := m.Architecture["input_modalities"]; ok {
			t.Error("should not have input_modalities")
		}
		if len(m.Capabilities) > 0 {
			t.Errorf("expected no capabilities, got %v", m.Capabilities)
		}
	})

	t.Run("tools", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Tools: true},
		}))
		if m.Capabilities == nil || m.Capabilities["function_calling"] != true {
			t.Error("expected function_calling: true")
		}
		if !stringSliceEqual(m.SupportedParameters, []string{"tools", "tool_choice"}) {
			t.Errorf("supported_parameters = %v", m.SupportedParameters)
		}
		if m.Architecture != nil {
			t.Error("should not have architecture")
		}
	})

	t.Run("reranker", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Reranker: true},
		}))
		if m.Capabilities == nil || m.Capabilities["reranker"] != true {
			t.Error("expected reranker: true")
		}
		if m.Architecture != nil {
			t.Error("should not have architecture")
		}
	})

	t.Run("embeddings", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Embeddings: true},
		}))
		if m.Capabilities == nil || m.Capabilities["embeddings"] != true {
			t.Error("expected embeddings: true")
		}
		if m.Architecture != nil {
			t.Error("should not have architecture")
		}
	})

	t.Run("context", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Context: 32768},
		}))
		if m.ContextLength != 32768 {
			t.Errorf("context_length = %d", m.ContextLength)
		}
		if m.ContextWindow != 32768 {
			t.Errorf("context_window = %d", m.ContextWindow)
		}
		if m.Architecture != nil {
			t.Error("should not have architecture")
		}
	})

	t.Run("audio_transcriptions", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"audio"}, Out: []string{"text"}},
		}))
		if m.Capabilities == nil || m.Capabilities["audio_transcriptions"] != true {
			t.Error("expected audio_transcriptions: true")
		}
	})

	t.Run("image_generation", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text"}, Out: []string{"image"}},
		}))
		if m.Capabilities == nil || m.Capabilities["image_generation"] != true {
			t.Error("expected image_generation: true")
		}
	})

	t.Run("image_to_image", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"image"}, Out: []string{"image"}},
		}))
		if m.Capabilities == nil || m.Capabilities["image_to_image"] != true {
			t.Error("expected image_to_image: true")
		}
	})

	t.Run("decisions", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text"}, Out: []string{"decisions"}},
		}))
		if m.Capabilities == nil || m.Capabilities["decisions"] != true {
			t.Error("expected decisions: true")
		}
	})

	t.Run("vision_decisions", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text", "image"}, Out: []string{"decisions"}},
		}))
		if m.Capabilities == nil || m.Capabilities["decisions"] != true || m.Capabilities["vision"] != true {
			t.Errorf("expected decisions and vision, got %v", m.Capabilities)
		}
	})

	t.Run("text_output_not_decisions", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text"}, Out: []string{"text"}},
		}))
		if _, ok := m.Capabilities["decisions"]; ok {
			t.Errorf("text model should not report decisions, got %v", m.Capabilities)
		}
	})

	t.Run("reasoning", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{
				Reasoning:        true,
				ReasoningEfforts: []string{"low", "medium", "high"},
			},
		}))
		if m.Capabilities == nil {
			t.Fatal("expected capabilities")
		}
		if _, ok := m.Capabilities["reasoning"]; ok {
			t.Errorf("capabilities.reasoning should be omitted: %v", m.Capabilities)
		}
		if effort, ok := m.Capabilities["effort"].(map[string]any); !ok || effort["supported"] != true {
			t.Errorf("anthropic effort capability = %v", m.Capabilities["effort"])
		}
		if thinking, ok := m.Capabilities["thinking"].(map[string]any); !ok || thinking["supported"] != true {
			t.Errorf("anthropic thinking capability = %v", m.Capabilities["thinking"])
		}
		if !stringSliceEqual(m.SupportedParameters, []string{"reasoning", "reasoning_effort"}) {
			t.Errorf("supported_parameters = %v", m.SupportedParameters)
		}
		meta, _ := m.Meta["llamaswap"].(map[string]any)
		if _, ok := meta["reasoning_efforts"]; ok {
			t.Errorf("meta reasoning_efforts alias should be omitted: %v", meta)
		}
		reasoning, _ := meta["reasoning"].(map[string]any)
		if reasoning["supported"] != true {
			t.Errorf("meta reasoning = %v", reasoning)
		}
		if _, ok := reasoning["default"]; ok {
			t.Errorf("meta reasoning should not include default: %v", reasoning)
		}
		if !anySliceStrEqual(reasoning["efforts"], []string{"low", "medium", "high"}) {
			t.Errorf("meta reasoning efforts = %v", reasoning["efforts"])
		}
		if m.Reasoning == nil || m.Reasoning.Mandatory ||
			!stringSliceEqual(m.Reasoning.SupportedEfforts, []string{"low", "medium", "high"}) {
			t.Errorf("openrouter reasoning = %+v", m.Reasoning)
		}
		if len(m.ReasoningOptions) != 1 || m.ReasoningOptions[0].Type != "effort" ||
			!stringSliceEqual(m.ReasoningOptions[0].Values, []string{"low", "medium", "high"}) {
			t.Errorf("reasoning_options = %+v", m.ReasoningOptions)
		}
		if !stringSliceEqual(m.Tags, []string{"reasoning"}) {
			t.Errorf("tags = %v", m.Tags)
		}
	})

	t.Run("reasoning_without_levels", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Reasoning: true},
		}))
		if m.Reasoning == nil || m.Reasoning.Mandatory {
			t.Errorf("openrouter reasoning = %+v", m.Reasoning)
		}
		if len(m.ReasoningOptions) != 0 {
			t.Errorf("reasoning_options should be omitted without levels: %+v", m.ReasoningOptions)
		}
		if effort, ok := m.Capabilities["effort"].(map[string]any); !ok || effort["supported"] != false {
			t.Errorf("anthropic effort capability = %v", m.Capabilities["effort"])
		}
		if !stringSliceEqual(m.Tags, []string{"reasoning"}) {
			t.Errorf("tags = %v", m.Tags)
		}
	})

	t.Run("metadata_reasoning_preserved_without_discovery", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Metadata: map[string]any{
				"reasoning":         true,
				"reasoning_efforts": []string{"low", "high"},
			},
		}))
		if m.Reasoning != nil || m.ReasoningOptions != nil || m.Tags != nil {
			t.Errorf("reasoning shapes should be omitted: %+v %+v %+v", m.Reasoning, m.ReasoningOptions, m.Tags)
		}
		meta, _ := m.Meta["llamaswap"].(map[string]any)
		if meta["reasoning"] != true {
			t.Errorf("custom metadata.reasoning = %v", meta["reasoning"])
		}
		if !anySliceStrEqual(meta["reasoning_efforts"], []string{"low", "high"}) {
			t.Errorf("custom metadata.reasoning_efforts = %v", meta["reasoning_efforts"])
		}
	})

	t.Run("metadata_reasoning_replaced_by_discovery", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Reasoning: true, ReasoningEfforts: []string{"low", "medium", "high"}},
			Metadata: map[string]any{
				"reasoning":         true,
				"reasoning_efforts": []string{"low", "high"},
			},
		}))
		meta, _ := m.Meta["llamaswap"].(map[string]any)
		if _, ok := meta["reasoning_efforts"]; ok {
			t.Errorf("meta reasoning_efforts alias should be omitted: %v", meta)
		}
		reasoning, ok := meta["reasoning"].(map[string]any)
		if !ok || reasoning["supported"] != true {
			t.Errorf("generated meta reasoning = %v", meta["reasoning"])
		}
		if !anySliceStrEqual(reasoning["efforts"], []string{"low", "medium", "high"}) {
			t.Errorf("generated meta reasoning efforts = %v", reasoning["efforts"])
		}
	})

	t.Run("empty_skip", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{}))
		if m.Architecture != nil {
			t.Error("should not have architecture")
		}
		if m.Capabilities != nil {
			t.Error("should not have capabilities")
		}
		if m.SupportedParameters != nil {
			t.Error("should not have supported_parameters")
		}
		if m.ContextLength != 0 {
			t.Error("should not have context_length")
		}
		if m.ContextWindow != 0 {
			t.Error("should not have context_window")
		}
	})

	t.Run("metadata_passthrough_with_caps", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text"}, Context: 4096},
			Metadata: map[string]any{
				"architecture":   "preserved",
				"custom_field":   "preserved",
				"capabilities":   "preserved",
				"context_window": 8192,
			},
		}))
		// generated top-level fields come from capabilities, not metadata
		if m.Architecture == nil || m.Architecture["input_modalities"] == nil {
			t.Fatal("architecture should be rendered, not from metadata")
		}
		if m.ContextWindow != 4096 {
			t.Errorf("top-level context_window = %d, want 4096", m.ContextWindow)
		}
		if m.Meta == nil || m.Meta["llamaswap"] == nil {
			t.Fatal("meta.llamaswap should exist")
		}
		// custom metadata is kept as configured under meta.llamaswap
		meta := m.Meta["llamaswap"].(map[string]any)
		if meta["architecture"] != "preserved" {
			t.Errorf("architecture = %v, want preserved", meta["architecture"])
		}
		if meta["capabilities"] != "preserved" {
			t.Errorf("capabilities = %v, want preserved", meta["capabilities"])
		}
		if meta["custom_field"] != "preserved" {
			t.Errorf("custom_field = %v, want preserved", meta["custom_field"])
		}
		if meta["context_window"] != float64(8192) { // JSON numbers decode as float64
			t.Errorf("context_window = %v, want 8192", meta["context_window"])
		}
	})

	t.Run("metadata_passthrough_no_caps", func(t *testing.T) {
		m := getModel(t, newServer(config.ModelConfig{
			Metadata: map[string]any{
				"architecture":   "preserved",
				"context_length": 4096,
				"capabilities":   "preserved",
				"context_window": 8192,
				"custom_field":   "preserved",
			},
		}))
		if m.Architecture != nil {
			t.Error("should not have architecture when caps is empty")
		}
		if m.Meta == nil || m.Meta["llamaswap"] == nil {
			t.Fatal("meta.llamaswap should exist")
		}
		meta := m.Meta["llamaswap"].(map[string]any)
		if _, ok := meta["architecture"]; !ok {
			t.Error("architecture should be preserved in metadata when caps is empty")
		}
		if _, ok := meta["context_length"]; !ok {
			t.Error("context_length should be preserved in metadata when caps is empty")
		}
		if _, ok := meta["context_window"]; !ok {
			t.Error("context_window should be preserved in metadata when caps is empty")
		}
	})
}

// TestServer_ModelStatus_Capabilities verifies the /api/events modelStatus
// payload carries capability booleans and context_length for configured models.
// The Models list reads both from this SSE payload.
func TestServer_ModelStatus_Capabilities(t *testing.T) {
	newServer := func(mc config.ModelConfig) *Server {
		s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
		s.cfg = config.Config{Models: map[string]config.ModelConfig{"m": mc}}
		return s
	}

	t.Run("renders capabilities and context", func(t *testing.T) {
		s := newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{
				In:      []string{"text", "image"},
				Tools:   true,
				Context: 128000,
			},
		})
		status := s.modelStatus()
		if len(status) != 1 {
			t.Fatalf("expected 1 model, got %d", len(status))
		}
		m := status[0]
		if m.Id != "m" {
			t.Errorf("id = %q, want m", m.Id)
		}
		if m.Capabilities == nil || m.Capabilities["vision"] != true {
			t.Errorf("vision = %v", m.Capabilities)
		}
		if m.Capabilities["function_calling"] != true {
			t.Errorf("function_calling = %v", m.Capabilities["function_calling"])
		}
		if m.ContextLength != 128000 {
			t.Errorf("context_length = %d, want 128000", m.ContextLength)
		}
	})

	t.Run("omits capabilities when empty", func(t *testing.T) {
		s := newServer(config.ModelConfig{})
		m := s.modelStatus()[0]
		if m.Capabilities != nil {
			t.Errorf("expected no capabilities, got %v", m.Capabilities)
		}
		if m.ContextLength != 0 {
			t.Errorf("expected no context_length, got %d", m.ContextLength)
		}
		if m.Modalities != nil {
			t.Errorf("expected no modalities, got %v", m.Modalities)
		}
	})

	// The Models list groups video models by output modality, which has no
	// capability flag: this payload is its only source for modalities.
	t.Run("carries output modalities for video models", func(t *testing.T) {
		s := newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{Out: []string{"video"}},
		})
		m := s.modelStatus()[0]
		if m.Modalities == nil {
			t.Fatal("expected modalities, got none")
		}
		if len(m.Modalities.Out) != 1 || m.Modalities.Out[0] != "video" {
			t.Errorf("modalities.out = %v, want [video]", m.Modalities.Out)
		}
		if m.Modalities.In != nil {
			t.Errorf("modalities.in = %v, want none", m.Modalities.In)
		}
		if len(m.Capabilities) != 0 {
			t.Errorf("expected no capability flags, got %v", m.Capabilities)
		}
	})

	t.Run("carries input modalities for vision models", func(t *testing.T) {
		s := newServer(config.ModelConfig{
			Capabilities: config.ModelCapConfig{In: []string{"text", "image"}, Out: []string{"text"}},
		})
		m := s.modelStatus()[0]
		if m.Modalities == nil {
			t.Fatal("expected modalities, got none")
		}
		if len(m.Modalities.In) != 2 || m.Modalities.In[1] != "image" {
			t.Errorf("modalities.in = %v, want [text image]", m.Modalities.In)
		}
		if len(m.Modalities.Out) != 1 || m.Modalities.Out[0] != "text" {
			t.Errorf("modalities.out = %v, want [text]", m.Modalities.Out)
		}
	})
}

func TestServer_ModelStatus_ReadySince(t *testing.T) {
	since := time.Date(2026, 9, 25, 6, 41, 37, 0, time.UTC)
	local := newStubRouter(nil, "")
	local.running = map[string]process.ProcessState{
		"ready":    process.StateReady,
		"stopping": process.StateStopping,
	}
	// stopping still has a timestamp to check that only ready models report it.
	local.readySince = map[string]time.Time{"ready": since, "stopping": since}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{
		"ready": {}, "stopping": {}, "stopped": {},
	}}

	got := make(map[string]string)
	uptime := make(map[string]int64)
	for _, m := range s.modelStatus() {
		got[m.Id] = m.ReadySince
		uptime[m.Id] = m.UptimeMs
	}
	if want := time.Since(since).Milliseconds(); uptime["ready"] < want-1000 || uptime["ready"] > want+1000 {
		t.Errorf("ready uptimeMs = %d, want about %d", uptime["ready"], want)
	}
	if uptime["stopping"] != 0 || uptime["stopped"] != 0 {
		t.Errorf("uptimeMs = %v, want 0 for models that are not ready", uptime)
	}
	want := map[string]string{
		"ready":    "2026-09-25T06:41:37Z",
		"stopping": "",
		"stopped":  "",
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s readySince = %q, want %q", id, got[id], w)
		}
	}
}

func TestServer_ModelStatus_LoadingProgress(t *testing.T) {
	progress := 0.4
	lp := &process.LoadingProgress{Progress: &progress, Message: "loading tensors"}
	local := newStubRouter(nil, "")
	local.running = map[string]process.ProcessState{
		"starting": process.StateStarting,
		"ready":    process.StateReady,
	}
	// ready still has progress to check that only starting models report it.
	local.loading = map[string]*process.LoadingProgress{"starting": lp, "ready": lp}
	s := newTestServer(local, newStubRouter(nil, ""))
	s.cfg = config.Config{Models: map[string]config.ModelConfig{
		"starting": {}, "ready": {}, "stopped": {},
	}}

	for _, m := range s.modelStatus() {
		if m.Id == "starting" {
			if m.LoadingProgress == nil || *m.LoadingProgress != progress || m.LoadingMessage != "loading tensors" {
				t.Errorf("starting: progress = %v, message = %q, want %v and %q", m.LoadingProgress, m.LoadingMessage, progress, "loading tensors")
			}
			continue
		}
		if m.LoadingProgress != nil || m.LoadingMessage != "" {
			t.Errorf("%s: progress = %v, message = %q, want neither", m.Id, m.LoadingProgress, m.LoadingMessage)
		}
	}
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func anySliceStrEqual(v any, want []string) bool {
	arr, ok := v.([]any)
	if !ok {
		return false
	}
	if len(arr) != len(want) {
		return false
	}
	for i := range arr {
		if s, ok := arr[i].(string); !ok || s != want[i] {
			return false
		}
	}
	return true
}
