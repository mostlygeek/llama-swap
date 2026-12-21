package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"

	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// apiPeer is one entry of /api/peers: the peer, how many models it provides,
// and its catalog discovery state when it has one.
type apiPeer struct {
	ID      string                    `json:"id"`
	Models  int                       `json:"models"`
	Catalog *router.PeerCatalogStatus `json:"catalog,omitempty"`
}

// peerStatus returns each configured peer, how many models it provides and,
// for peers with a catalog, the state of model discovery, sorted by ID.
func (s *Server) peerStatus() []apiPeer {
	statuses := make(map[string]router.PeerCatalogStatus)
	for _, status := range s.peer.CatalogStatus() {
		statuses[status.PeerID] = status
	}

	peers := make([]apiPeer, 0, len(s.cfg.Peers))
	for peerID := range s.cfg.Peers {
		p := apiPeer{ID: peerID, Models: len(s.cfg.PeerModelIDs(peerID))}
		if status, ok := statuses[peerID]; ok {
			p.Catalog = &status
		}
		peers = append(peers, p)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].ID < peers[j].ID })
	return peers
}

// handleAPIPeers reports each configured peer, how many models it provides
// and, for peers with a catalog, the state of model discovery.
func (s *Server) handleAPIPeers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.peerStatus())
}

// handleAPIRefreshPeer fetches a peer's model catalog now and responds with
// the peer's updated status. Peers without model discovery are a no-op. A
// failed fetch keeps the last model list and responds 502 with the error.
func (s *Server) handleAPIRefreshPeer(w http.ResponseWriter, r *http.Request) {
	peerID := r.PathValue("peer")
	if _, err := s.peer.RefreshCatalog(r.Context(), peerID); err != nil {
		if errors.Is(err, router.ErrPeerNotFound) {
			swaputil.SendResponse(w, r, http.StatusNotFound, "peer not found: "+peerID)
			return
		}
		swaputil.SendResponse(w, r, http.StatusBadGateway, "refreshing peer "+peerID+": "+err.Error())
		return
	}
	for _, p := range s.peerStatus() {
		if p.ID == peerID {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(p)
			return
		}
	}
}
