package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// fleetConfig wires cfg.Peers to a set of test peers. ProxyURL is parsed by
// the loader normally; here the test fills it in by hand.
func fleetConfig(t *testing.T, peers map[string]config.PeerConfig) config.Config {
	t.Helper()
	cfg := config.Config{Peers: peers}
	for id, p := range peers {
		u, err := url.Parse(p.Proxy)
		if err != nil {
			t.Fatalf("parse peer %s proxy: %v", id, err)
		}
		p.ProxyURL = u
		cfg.Peers[id] = p
	}
	return cfg
}

func TestServer_Fleet_ClassifiesPeers(t *testing.T) {
	var versionHits, statsHits atomic.Int32

	// A live llama-swap peer.
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			versionHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer peer-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"version":"v1.2.3","commit":"abcdef1234","build_date":"2026-01-01"}`))
		case "/api/metrics/stats":
			statsHits.Add(1)
			_, _ = w.Write([]byte(`{"total_requests":7,"total_input_tokens":10,"total_output_tokens":20}`))
		case "/api/hardware":
			_, _ = w.Write([]byte(`{"gpus":1}`))
		case "/api/performance":
			_, _ = w.Write([]byte(`{"enabled":true,"sys_stats":[{"timestamp":"2026-01-01T00:00:00Z","cpu_util_per_core":[12.5,87.5],"mem_total_mb":16384,"mem_used_mb":8192,"disk_total_mb":512000,"disk_free_mb":102400}],"gpu_stats":[{"gpu_util_pct":35,"mem_used_mb":4096,"mem_total_mb":24576}]}`))
		case "/running":
			_, _ = w.Write([]byte(`{"running":[{"model":"remote-model","state":"loaded","cmd":"secret-cmd-line","proxy":"http://secret"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer live.Close()

	// A reachable non-llama-swap peer.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	// A dead peer: reserved port with no listener is not deterministic, so a
	// closed server stands in.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	// An auth-failing peer: a live llama-swap that rejects the key.
	authFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer authFail.Close()

	cfg := fleetConfig(t, map[string]config.PeerConfig{
		"z-live":     {Proxy: live.URL, ApiKey: "peer-key"},
		"a-upstream": {Proxy: upstream.URL},
		"m-dead":     {Proxy: deadURL},
		"b-auth":     {Proxy: authFail.URL, ApiKey: "wrong-key"},
	})

	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/fleet", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	var got struct {
		FetchedAt time.Time `json:"fetched_at"`
		Peers     []struct {
			ID      string          `json:"id"`
			Status  string          `json:"status"`
			Kind    string          `json:"kind"`
			Version string          `json:"version"`
			Error   string          `json:"error"`
			Models  []string        `json:"models"`
			Stats   json.RawMessage `json:"stats"`
			Hw      json.RawMessage `json:"hardware"`
			Perf    json.RawMessage `json:"performance"`
			Loaded  []struct {
				Model string `json:"model"`
				State string `json:"state"`
			} `json:"loaded_models"`
		} `json:"peers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if len(got.Peers) != 4 {
		t.Fatalf("peers = %d, want 4", len(got.Peers))
	}
	byID := map[string]map[string]any{}
	var order []string
	for _, p := range got.Peers {
		order = append(order, p.ID)
		byID[p.ID] = map[string]any{
			"status": p.Status, "kind": p.Kind, "version": p.Version, "error": p.Error,
			"stats": string(p.Stats), "hw": string(p.Hw), "perf": string(p.Perf), "loaded": p.Loaded,
		}
	}

	// Sorted by peer ID.
	if strings.Join(order, ",") != "a-upstream,b-auth,m-dead,z-live" {
		t.Fatalf("peer order = %v", order)
	}

	if byID["z-live"]["status"] != "live" || byID["z-live"]["kind"] != "llama-swap" {
		t.Fatalf("live peer = %+v", byID["z-live"])
	}
	if v, _ := byID["z-live"]["version"].(string); !strings.HasPrefix(v, "v1.2.3") || !strings.Contains(v, "abcdef1") {
		t.Fatalf("live version = %q", v)
	}
	if s, _ := byID["z-live"]["stats"].(string); !strings.Contains(s, "total_requests") {
		t.Fatalf("live stats = %q", s)
	}
	if h, _ := byID["z-live"]["hw"].(string); !strings.Contains(h, "gpus") {
		t.Fatalf("live hardware = %q", h)
	}
	if pf, _ := byID["z-live"]["perf"].(string); !strings.Contains(pf, "sys_stats") || !strings.Contains(pf, "disk_free_mb") {
		t.Fatalf("live performance = %q", pf)
	}
	loadedJSON, _ := json.Marshal(byID["z-live"]["loaded"])
	if !strings.Contains(string(loadedJSON), "remote-model") {
		t.Fatalf("loaded models = %s", loadedJSON)
	}

	if byID["a-upstream"]["status"] != "upstream" || byID["a-upstream"]["kind"] != "" {
		t.Fatalf("upstream peer = %+v", byID["a-upstream"])
	}
	if byID["b-auth"]["status"] != "upstream" {
		t.Fatalf("auth-failing peer = %+v (reachable non-2xx is upstream)", byID["b-auth"])
	}
	if byID["m-dead"]["status"] != "unreachable" || byID["m-dead"]["error"] == "" {
		t.Fatalf("dead peer = %+v", byID["m-dead"])
	}

	// The proxy URL and API key never reach the response.
	body := w.Body.String()
	for _, secret := range []string{"apiKey", "peer-key", "proxy", "secret-cmd-line"} {
		if strings.Contains(body, secret) {
			t.Fatalf("response leaks %q: %s", secret, body)
		}
	}

	if versionHits.Load() == 0 || statsHits.Load() == 0 {
		t.Fatalf("live peer not actually probed: version=%d stats=%d", versionHits.Load(), statsHits.Load())
	}
}

func TestServer_Fleet_CacheSharesOneRound(t *testing.T) {
	var versionHits atomic.Int32
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			versionHits.Add(1)
			_, _ = w.Write([]byte(`{"version":"v1"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer live.Close()

	cfg := fleetConfig(t, map[string]config.PeerConfig{
		"only": {Proxy: live.URL},
	})
	s := newTestServerWithConfig(cfg, newStubRouter(nil, ""), newStubRouter(nil, ""))

	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/fleet", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, w.Code)
		}
	}
	// The TTL cache means one probe round serves all three requests.
	if hits := versionHits.Load(); hits != 1 {
		t.Fatalf("version probes = %d, want 1 (cache)", hits)
	}
}

func TestServer_Fleet_NoPeers(t *testing.T) {
	s := newTestServer(newStubRouter(nil, ""), newStubRouter(nil, ""))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/fleet", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got struct {
		Peers []any `json:"peers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Peers) != 0 {
		t.Fatalf("peers = %d, want 0", len(got.Peers))
	}
}
