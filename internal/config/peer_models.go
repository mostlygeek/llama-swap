package config

import (
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	DefaultPeerCatalogPath    = "/v1/models"
	DefaultPeerCatalogRefresh = 120
	DefaultPeerCatalogLimit   = 512
	MinPeerCatalogRefresh     = 10
)

// PeerCatalogConfig controls model discovery from a peer's model listing.
type PeerCatalogConfig struct {
	// Path is appended to the peer's proxy URL to fetch its model list.
	Path string `yaml:"path"`
	// Refresh is how often, in seconds, the catalog is fetched again.
	Refresh int `yaml:"refresh"`
	// Limit caps how many discovered models are kept from this peer.
	Limit int `yaml:"limit"`
	// Transitive imports entries the peer itself proxies from its own peers,
	// and its aliases. They are skipped by default.
	Transitive bool `yaml:"transitive"`
	// Disabled turns catalog fetching off entirely: no live or cached
	// catalog is applied, and only literal model IDs route. Path, Refresh,
	// Limit and Transitive have no effect while it is set.
	Disabled bool `yaml:"disabled"`
}

const (
	peerRuleAdd    = "add"
	peerRuleRemove = "remove"
)

// parsePeerModelEntry splits one models list entry. An entry that starts
// with "add" or "remove" followed by whitespace is a rule and the rest is
// its regex. Any other entry is a literal model ID and kind is empty.
func parsePeerModelEntry(entry string) (kind, value string) {
	entry = strings.TrimSpace(entry)
	for _, keyword := range []string{peerRuleAdd, peerRuleRemove} {
		rest, found := strings.CutPrefix(entry, keyword)
		if !found {
			continue
		}
		if rest == "" {
			return keyword, ""
		}
		if rest[0] == ' ' || rest[0] == '\t' {
			return keyword, strings.TrimSpace(rest)
		}
	}
	return "", entry
}

// normalizePeerModels validates the models list and enables the catalog.
// Every peer fetches its catalog so literal models can carry the peer's
// metadata; only add/remove rules turn discovery on. A disabled catalog
// fetches nothing, so an omitted models list stays empty instead of
// defaulting to discovery.
func normalizePeerModels(c *rawPeerConfig) error {
	if len(c.Models) == 0 && !catalogDisabled(c.Catalog) {
		// An omitted models list discovers everything the peer lists.
		c.Models = []string{peerRuleAdd + " .*"}
		if c.Catalog == nil {
			c.Catalog = &PeerCatalogConfig{}
		}
	}

	hasAdd := false
	hasRules := false
	for i, entry := range c.Models {
		kind, value := parsePeerModelEntry(entry)
		switch kind {
		case "":
			if value == "" {
				return fmt.Errorf("models[%d]: model ID cannot be empty", i)
			}
			continue
		case peerRuleRemove:
			if !hasAdd {
				return fmt.Errorf("models[%d]: %q has nothing to remove, put an add rule before it", i, entry)
			}
		case peerRuleAdd:
			hasAdd = true
		}
		if value == "" {
			return fmt.Errorf("models[%d]: %q needs a regex after %s", i, entry, kind)
		}
		if _, err := regexp.Compile(value); err != nil {
			return fmt.Errorf("models[%d]: invalid regex in %q: %w", i, entry, err)
		}
		hasRules = true
	}
	if hasRules && c.Catalog == nil {
		c.Catalog = &PeerCatalogConfig{}
	}
	if c.Catalog == nil {
		c.Catalog = &PeerCatalogConfig{}
		c.catalogImplicit = true
	}

	if cat := c.Catalog; cat != nil {
		if cat.Path == "" {
			cat.Path = DefaultPeerCatalogPath
		}
		if !strings.HasPrefix(cat.Path, "/") {
			return fmt.Errorf("catalog.path must start with /")
		}
		if cat.Refresh == 0 {
			cat.Refresh = DefaultPeerCatalogRefresh
		}
		if cat.Refresh < MinPeerCatalogRefresh {
			return fmt.Errorf("catalog.refresh must be at least %d seconds", MinPeerCatalogRefresh)
		}
		if cat.Limit == 0 {
			cat.Limit = DefaultPeerCatalogLimit
		}
		if cat.Limit < 0 {
			return fmt.Errorf("catalog.limit cannot be negative")
		}
	}
	return nil
}

// CatalogDisabled reports whether catalog fetching is disabled for the peer.
func (c PeerConfig) CatalogDisabled() bool {
	return catalogDisabled(c.Catalog)
}

func catalogDisabled(cat *PeerCatalogConfig) bool {
	return cat != nil && cat.Disabled
}

// Discovery reports whether add/remove rules discover models from the
// peer's catalog. Literal-only peers still fetch the catalog for metadata but
// do not admit other models. A disabled catalog discovers nothing.
func (c PeerConfig) Discovery() bool {
	return !c.catalogImplicit && c.Catalog != nil && !catalogDisabled(c.Catalog)
}

// LiteralModels returns the models list entries that name a model, leaving
// out add and remove rules. Literal models are always routable.
func (c PeerConfig) LiteralModels() []string {
	literals := make([]string, 0, len(c.Models))
	for _, entry := range c.Models {
		if kind, value := parsePeerModelEntry(entry); kind == "" && value != "" {
			literals = append(literals, value)
		}
	}
	return literals
}

// SelectCatalogModels applies the peer's models rules to the IDs in its
// catalog and returns the discovered model IDs, sorted, excluding literal
// models. Rules run top to bottom: add adds matching IDs and remove removes
// matching IDs added before it. Regexes match anywhere in the ID.
// Results beyond the catalog limit are dropped and counted in truncated.
func (c PeerConfig) SelectCatalogModels(ids []string) (selected []string, truncated int) {
	if catalogDisabled(c.Catalog) {
		// A disabled catalog never supplies models; only literals route.
		return nil, 0
	}
	chosen := make(map[string]struct{})
	for _, entry := range c.Models {
		kind, pattern := parsePeerModelEntry(entry)
		if kind == "" || pattern == "" {
			continue
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			// Validated at load; only hand-built configs reach this.
			continue
		}
		if kind == peerRuleAdd {
			for _, id := range ids {
				if re.MatchString(id) {
					chosen[id] = struct{}{}
				}
			}
		} else {
			for id := range chosen {
				if re.MatchString(id) {
					delete(chosen, id)
				}
			}
		}
	}
	for _, literal := range c.LiteralModels() {
		delete(chosen, literal)
	}

	selected = make([]string, 0, len(chosen))
	for id := range chosen {
		selected = append(selected, id)
	}
	sort.Strings(selected)
	if c.Catalog != nil && c.Catalog.Limit > 0 && len(selected) > c.Catalog.Limit {
		truncated = len(selected) - c.Catalog.Limit
		selected = selected[:c.Catalog.Limit]
	}
	return selected, truncated
}

// DiscoveredPeerModel is one model found in a peer's catalog.
type DiscoveredPeerModel struct {
	ID string
	// Record is the peer's /v1/models entry for the model. It may be nil.
	Record map[string]any
}

// PeerTarget is the peer and the peer's own model ID a name routes to.
type PeerTarget struct {
	PeerID  string
	ModelID string
}

// PeerIndex is an immutable view of every routable peer model.
type PeerIndex struct {
	// catalogs is each peer's complete catalog input, as last given to
	// SetDiscoveredPeerModels: literal models with their records and names
	// that collided included. Rebuilds start from it, so one peer's refresh
	// keeps every other peer's records and lets a name freed by a removed
	// model route without its own peer refreshing.
	catalogs map[string][]DiscoveredPeerModel
	models   map[string][]string
	records  map[string]map[string]any
	routes   map[string]PeerTarget
}

// peerModels holds the current peer index. It is shared by every copy of the
// Config it was created for, so discovery updates reach all of them.
type peerModels struct {
	mu  sync.Mutex
	cfg Config
	cur atomic.Pointer[PeerIndex]
	// Collisions from the most recent rebuild, including changes caused
	// by other peers claiming or releasing a name. Guarded by mu.
	dropped map[string][]string
}

func newPeerModels(cfg Config) *peerModels {
	pm := &peerModels{cfg: cfg}
	idx, _ := buildPeerIndex(&pm.cfg, nil)
	pm.cur.Store(idx)
	return pm
}

// PeerSnapshot pins the current routing index for a multi-model read.
// Treat its model slices and records as read-only.
func (c *Config) PeerSnapshot() *PeerIndex {
	if c.peerModels != nil {
		return c.peerModels.cur.Load()
	}
	// Configs built without LoadConfig (mostly tests) have no shared index.
	idx, _ := buildPeerIndex(c, nil)
	return idx
}

// buildPeerIndex indexes literal peer models plus discovered ones. Discovered
// models whose fully qualified name collides with a local model, alias,
// selector, profile pin or another peer model are dropped and returned.
func buildPeerIndex(c *Config, discovered map[string][]DiscoveredPeerModel) (*PeerIndex, map[string][]string) {
	idx := &PeerIndex{
		catalogs: make(map[string][]DiscoveredPeerModel, len(discovered)),
		models:   make(map[string][]string),
		records:  make(map[string]map[string]any),
		routes:   make(map[string]PeerTarget),
	}
	for peerID, list := range discovered {
		idx.catalogs[peerID] = list
	}

	peerIDs := make([]string, 0, len(c.Peers))
	for peerID := range c.Peers {
		peerIDs = append(peerIDs, peerID)
	}
	sort.Strings(peerIDs)

	// Index pins and any aliases missing from hand-built configs once per
	// refresh, instead of scanning all local models for each catalog entry.
	extra := make(map[string]bool)
	if len(discovered) > 0 {
		for _, model := range c.Models {
			for _, alias := range model.Aliases {
				if _, indexed := c.aliases[alias]; !indexed {
					extra[alias] = true
				}
			}
		}
		for _, profile := range c.Profiles {
			for pin := range profile.Pins {
				extra[pin] = true
			}
		}
	}
	reserved := func(fqn string) bool {
		_, local := c.Models[fqn]
		_, alias := c.aliases[fqn]
		_, selector := c.Selectors[fqn]
		return local || alias || selector || extra[fqn]
	}

	seen := make(map[string]map[string]struct{}, len(peerIDs))
	add := func(peerID, modelID string) {
		seen[peerID][modelID] = struct{}{}
		idx.models[peerID] = append(idx.models[peerID], modelID)
		idx.routes[PeerModelFQN(peerID, modelID)] = PeerTarget{PeerID: peerID, ModelID: modelID}
	}

	// Literal models were validated at load and always win.
	for _, peerID := range peerIDs {
		seen[peerID] = make(map[string]struct{})
		for _, modelID := range c.Peers[peerID].LiteralModels() {
			if _, dup := seen[peerID][modelID]; !dup {
				add(peerID, modelID)
			}
		}
	}

	dropped := make(map[string][]string)
	for _, peerID := range peerIDs {
		for _, model := range discovered[peerID] {
			fqn := PeerModelFQN(peerID, model.ID)
			if _, literal := seen[peerID][model.ID]; literal {
				if model.Record != nil {
					idx.records[fqn] = model.Record
				}
				continue
			}
			if _, taken := idx.routes[fqn]; taken || reserved(fqn) {
				dropped[peerID] = append(dropped[peerID], fqn)
				continue
			}
			add(peerID, model.ID)
			if model.Record != nil {
				idx.records[fqn] = model.Record
			}
		}
	}

	// An unqualified name routes only when exactly one peer provides it and
	// it is not itself a fully qualified name.
	bare := make(map[string][]PeerTarget)
	for _, peerID := range peerIDs {
		for _, modelID := range idx.models[peerID] {
			bare[modelID] = append(bare[modelID], PeerTarget{PeerID: peerID, ModelID: modelID})
		}
	}
	for modelID, targets := range bare {
		if len(targets) != 1 {
			continue
		}
		if _, isFQN := idx.routes[modelID]; isFQN {
			continue
		}
		idx.routes[modelID] = targets[0]
	}

	return idx, dropped
}

// PeerModelIDs returns every model the peer currently provides: its literal
// models followed by discovered models.
func (c *Config) PeerModelIDs(peerID string) []string {
	return c.PeerSnapshot().ModelIDs(peerID)
}

// ModelIDs returns the peer's models at the time of the snapshot.
func (idx *PeerIndex) ModelIDs(peerID string) []string {
	return idx.models[peerID]
}

// PeerModelRecord returns the peer's /v1/models entry for one of its models,
// when the model was seen in the peer's catalog.
func (c *Config) PeerModelRecord(peerID, modelID string) (map[string]any, bool) {
	return c.PeerSnapshot().Record(peerID, modelID)
}

// Record looks up the catalog entry in the same snapshot as ModelIDs.
func (idx *PeerIndex) Record(peerID, modelID string) (map[string]any, bool) {
	record, ok := idx.records[PeerModelFQN(peerID, modelID)]
	return record, ok
}

func samePeerModel(a, b DiscoveredPeerModel) bool {
	// A missing record and a present but empty object differ for PeerModelRecord.
	return a.ID == b.ID && (a.Record == nil) == (b.Record == nil) &&
		maps.EqualFunc(a.Record, b.Record, reflect.DeepEqual)
}

// SetDiscoveredPeerModels replaces the models discovered for a peer. It
// reports the fully qualified names dropped by each peer due to collisions,
// and whether the set of models or their records changed.
// The returned map and its slices are read-only.
func (c *Config) SetDiscoveredPeerModels(peerID string, models []DiscoveredPeerModel) (dropped map[string][]string, changed bool) {
	pm := c.peerModels
	if pm == nil {
		return nil, false
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()

	cur := pm.cur.Load()
	// A refresh normally returns the same models and metadata. Avoid
	// rebuilding and comparing every peer's routes when one input is unchanged.
	if previous, ok := cur.catalogs[peerID]; !ok || !slices.EqualFunc(previous, models, samePeerModel) {
		discovered := make(map[string][]DiscoveredPeerModel, len(cur.catalogs)+1)
		for id, list := range cur.catalogs {
			discovered[id] = list
		}
		discovered[peerID] = models

		next, all := buildPeerIndex(&pm.cfg, discovered)
		changed = !reflect.DeepEqual(cur.models, next.models) || !reflect.DeepEqual(cur.records, next.records)
		pm.dropped = all
		pm.cur.Store(next)
	}

	return pm.dropped, changed
}

// DiscoveryPeerFor reports whether name has the form <peerID>/<model> for a
// peer that discovers its models. Such names cannot be checked when the
// config loads, so they are accepted and resolved when requested.
func (c *Config) DiscoveryPeerFor(name string) (peerID, modelID string, ok bool) {
	for id, peer := range c.Peers {
		if !peer.Discovery() {
			continue
		}
		if rest, found := strings.CutPrefix(name, id+"/"); found && rest != "" {
			if len(id) > len(peerID) {
				peerID, modelID, ok = id, rest, true
			}
		}
	}
	return peerID, modelID, ok
}
