package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/tidwall/gjson"
)

// Fleet status (issue #31): a server-side aggregate over the configured
// peers. The dashboard cannot poll peers itself — peer apiKeys are
// injected server-side only, a peer's CORS policy is its own, and an HTTPS
// dashboard cannot fetch an HTTP LAN peer — so llama-swap probes on the
// UI's behalf.

const (
	// fleetProbeTimeout bounds one peer's version probe. Deliberately short:
	// the peer's own responseHeader timeout defaults to 60s and would stall
	// the tab on a dead peer.
	fleetProbeTimeout = 3 * time.Second
	// fleetStatsTimeout bounds the stats/hardware fetches for live peers.
	fleetStatsTimeout = 5 * time.Second
	// fleetMaxConcurrent bounds how many peers are probed at once.
	fleetMaxConcurrent = 8
	// fleetCacheTTL is how long a /api/fleet response is reused, so N open
	// dashboards do not multiply N×peers probes against each peer.
	fleetCacheTTL = 4 * time.Second
)

// Peer fleet states. "upstream" means the peer answered but is not a
// llama-swap (it may be any /v1 server); its configured models are shown
// but it has no stats.
const (
	fleetLive        = "live"
	fleetUpstream    = "upstream"
	fleetUnreachable = "unreachable"
)

// FleetPeer is one peer's row in the fleet response.
type FleetPeer struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	// Kind is "llama-swap" for live peers, "" otherwise.
	Kind string `json:"kind,omitempty"`
	// Version is the peer's reported version string, when it is a llama-swap.
	Version string `json:"version,omitempty"`
	// Error carries the probe failure for unreachable peers.
	Error string `json:"error,omitempty"`
	// Models are the peer's configured or catalog-discovered model IDs.
	Models []string `json:"models"`
	// Catalog mirrors the peer's model-discovery status, when it has one.
	Catalog *router.PeerCatalogStatus `json:"catalog,omitempty"`
	// Stats is the peer's /api/metrics/stats payload verbatim (llama-swap
	// peers only); nil when unavailable.
	Stats json.RawMessage `json:"stats,omitempty"`
	// Hardware is the peer's /api/hardware payload verbatim.
	Hardware json.RawMessage `json:"hardware,omitempty"`
	// Performance is the peer's /api/performance payload verbatim: rolling
	// sys_stats (CPU/mem/swap/load/disk) and gpu_stats time series.
	Performance json.RawMessage `json:"performance,omitempty"`
	// LoadedModels lists the models the peer currently has loaded (from its
	// /running listing), with each model's process state.
	LoadedModels []FleetLoadedModel `json:"loaded_models"`
}

// FleetLoadedModel is one loaded model on a peer.
type FleetLoadedModel struct {
	Model string `json:"model"`
	State string `json:"state"`
}

// FleetResponse is the /api/fleet payload. It never contains a peer's proxy
// URL or API key.
type FleetResponse struct {
	FetchedAt time.Time   `json:"fetched_at"`
	Peers     []FleetPeer `json:"peers"`
}

// fleetCache memoizes the last fleet response for fleetCacheTTL so several
// open dashboards share one probe round.
type fleetCache struct {
	mu      sync.Mutex
	data    *FleetResponse
	expires time.Time
}

func (c *fleetCache) get() *FleetResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data != nil && time.Now().Before(c.expires) {
		return c.data
	}
	return nil
}

func (c *fleetCache) put(data *FleetResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = data
	c.expires = time.Now().Add(fleetCacheTTL)
}

// handleAPIFleet serves the aggregated peer fleet status.
//
// Limitation: tailcat peers (tailcatKey) need the tailcat transport and are
// not probed by this plain-HTTP client; they show as unreachable even when
// healthy. Peers with a plain apiKey are probed with the same headers
// routing injects.
func (s *Server) handleAPIFleet(w http.ResponseWriter, r *http.Request) {
	if data := s.fleetCache.get(); data != nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(data)
		return
	}

	peerIDs := make([]string, 0, len(s.cfg.Peers))
	for id := range s.cfg.Peers {
		peerIDs = append(peerIDs, id)
	}
	sort.Strings(peerIDs)

	peers := make([]FleetPeer, len(peerIDs))
	sem := make(chan struct{}, fleetMaxConcurrent)
	var wg sync.WaitGroup
	for i, id := range peerIDs {
		wg.Add(1)
		go func(idx int, peerID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			peers[idx] = s.fleetPeer(r.Context(), peerID)
		}(i, id)
	}
	wg.Wait()

	data := &FleetResponse{FetchedAt: time.Now().UTC(), Peers: peers}
	s.fleetCache.put(data)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

// fleetPeer probes one peer and fills its row. Every error is isolated to
// the row: one bad peer never fails the response.
func (s *Server) fleetPeer(ctx context.Context, peerID string) FleetPeer {
	row := FleetPeer{ID: peerID, Status: fleetUnreachable, Models: []string{}, LoadedModels: []FleetLoadedModel{}}

	peerCfg, ok := s.cfg.Peers[peerID]
	if !ok || peerCfg.ProxyURL == nil {
		row.Error = "peer has no proxy URL"
		return row
	}

	// Configured literal models plus catalog-discovered ones.
	row.Models = s.cfg.PeerModelIDs(peerID)
	if row.Models == nil {
		row.Models = []string{}
	}
	for _, cs := range s.peer.CatalogStatus() {
		if cs.PeerID == peerID {
			status := cs
			row.Catalog = &status
			break
		}
	}

	version, err := s.fleetGetJSON(ctx, peerCfg, *peerCfg.ProxyURL, "api/version", fleetProbeTimeout)
	if err != nil {
		// Transport-level failure: dead peer, DNS, timeout.
		row.Error = err.Error()
		return row
	}
	if version == nil || version.Get("version").String() == "" {
		// Reachable, but not a llama-swap (404/401 or non-JSON).
		row.Status = fleetUpstream
		return row
	}

	row.Status = fleetLive
	row.Kind = "llama-swap"
	row.Version = version.Get("version").String()
	if commit := version.Get("commit").String(); commit != "" {
		row.Version += " (" + commit[:min(7, len(commit))] + ")"
	}

	if stats, err := s.fleetGetJSON(ctx, peerCfg, *peerCfg.ProxyURL, "api/metrics/stats", fleetStatsTimeout); err == nil && stats != nil {
		row.Stats = json.RawMessage(stats.Raw)
	}
	if hw, err := s.fleetGetJSON(ctx, peerCfg, *peerCfg.ProxyURL, "api/hardware", fleetStatsTimeout); err == nil && hw != nil {
		row.Hardware = json.RawMessage(hw.Raw)
	}
	if perf, err := s.fleetGetJSON(ctx, peerCfg, *peerCfg.ProxyURL, "api/performance", fleetStatsTimeout); err == nil && perf != nil {
		row.Performance = trimPerformance(perf)
	}
	if loaded, err := s.fleetGetJSON(ctx, peerCfg, *peerCfg.ProxyURL, "running", fleetStatsTimeout); err == nil && loaded != nil {
		row.LoadedModels = fleetLoadedModels(loaded)
	}
	return row
}

// fleetPerformanceTicks bounds how many history ticks per series the fleet
// payload forwards. A peer keeps hours of history; the dashboard wants a
// recent trend, not the whole window.
const fleetPerformanceTicks = 40

// trimPerformance rebuilds the peer's performance payload with only the last
// fleetPerformanceTicks entries of each series, so one fleet round does not
// carry megabytes of history. Each element is re-emitted from its original
// JSON text (gjson.Result.Raw) — marshaling the Result structs directly would
// serialize gjson's own fields instead of the peer's data.
func trimPerformance(perf *gjson.Result) json.RawMessage {
	if perf == nil {
		return nil
	}
	join := func(name string) string {
		arr := perf.Get(name).Array()
		if len(arr) > fleetPerformanceTicks {
			arr = arr[len(arr)-fleetPerformanceTicks:]
		}
		parts := make([]string, 0, len(arr))
		for _, e := range arr {
			parts = append(parts, e.Raw)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	out := fmt.Sprintf(`{"enabled":%t,"sys_stats":%s,"gpu_stats":%s}`,
		perf.Get("enabled").Bool(), join("sys_stats"), join("gpu_stats"))
	return json.RawMessage(out)
}

// fleetLoadedModels flattens the peer's /running listing into model+state
// pairs. Command lines and peer config paths are deliberately dropped: the
// fleet response never carries peer configuration.
func fleetLoadedModels(running *gjson.Result) []FleetLoadedModel {
	out := make([]FleetLoadedModel, 0, 4)
	for _, entry := range running.Get("running").Array() {
		model := entry.Get("model").String()
		if model == "" {
			continue
		}
		out = append(out, FleetLoadedModel{Model: model, State: entry.Get("state").String()})
	}
	return out
}

// fleetGetJSON issues one authenticated GET against a peer endpoint. It
// returns the parsed body, a nil result with a nil error when the peer
// answered with a non-2xx (reachable, but not a llama-swap or it refused
// the key), and an error only for transport failures.
func (s *Server) fleetGetJSON(ctx context.Context, peerCfg config.PeerConfig, base url.URL, endpoint string, timeout time.Duration) (*gjson.Result, error) {
	peerCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	target := base.JoinPath(endpoint)
	req, err := http.NewRequestWithContext(peerCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	// Inject the peer key exactly as routing does (internal/router/peer.go).
	if peerCfg.ApiKey != "" {
		req.Header.Set("Authorization", "Bearer "+peerCfg.ApiKey)
		req.Header.Set("x-api-key", peerCfg.ApiKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("peer unreachable: %w", err)
	}
	defer func() {
		// Bound the drain: a broken or hostile peer must not feed the
		// connection until the timeout (the router's catalog fetch has the
		// same cap).
		_, _ = io.CopyN(io.Discard, resp.Body, 1<<20)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading peer response: %w", err)
	}
	if !gjson.Valid(string(body)) {
		return nil, nil
	}
	result := gjson.ParseBytes(body)
	return &result, nil
}
