package config

import (
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/tailcat"
)

type PeerDictionaryConfig map[string]PeerConfig
type PeerConfig struct {
	Proxy      string   `yaml:"proxy"`
	ProxyURL   *url.URL `yaml:"-"`
	ApiKey     string   `yaml:"apiKey"`
	TailcatKey string   `yaml:"tailcatKey"`

	// EnablePassthroughAuth forwards the client's Authorization and
	// x-api-key headers to the peer. Off by default so a client's key for
	// this llama-swap is not leaked to a third party.
	EnablePassthroughAuth bool `yaml:"enablePassthroughAuth"`

	// Models lists literal model IDs, which are always routable, and
	// "add <regex>" / "remove <regex>" rules applied to the peer's
	// catalog. Use LiteralModels for just the model IDs.
	Models []string `yaml:"models"`

	// Catalog fetches the peer's model list. Peers with rules use it to
	// discover models; literal-only peers use it to attach catalog metadata
	// to their models. Disabled leaves only the literal models routable.
	Catalog *PeerCatalogConfig `yaml:"catalog,omitempty"`

	// catalogImplicit marks the catalog default added to a peer that only
	// lists literal models. It fetches metadata but does not enable model
	// discovery rules.
	catalogImplicit bool

	Filters Filters `yaml:"filters"`

	// Timeout settings for proxy connections
	Timeouts TimeoutsConfig `yaml:"timeouts"`

	tailcatBlob       string
	tailcatPrivateKey *tailcat.PrivateKey
}

// Tailcat returns the Tailcat-specific peer settings derived while validating
// a tailcat:// proxy. PrivateKey is parsed key material, retained so callers do
// not need to read the key file again. found is false for non-Tailcat peers.
func (c PeerConfig) Tailcat() (key, blob string, privateKey *tailcat.PrivateKey, found bool) {
	if c.tailcatBlob == "" {
		return "", "", nil, false
	}
	return c.TailcatKey, c.tailcatBlob, c.tailcatPrivateKey, true
}

type rawPeerConfig PeerConfig

// PeerModelFQN returns the fully qualified routing name for a peer model.
// Peer and model IDs may both contain slashes, so callers must treat the
// result as an exact configured name rather than parsing it by segments.
func PeerModelFQN(peerID, modelID string) string {
	return peerID + "/" + modelID
}

// ResolvePeerModel resolves an exact fully qualified peer model name or an
// unqualified model name provided by exactly one peer. Fully qualified names
// take precedence over unqualified names that happen to contain the same text.
// It covers literal models and models discovered from peer catalogs.
func (c *Config) ResolvePeerModel(search string) (peerID, modelID string, found bool) {
	return c.PeerSnapshot().Resolve(search)
}

// Resolve looks up a bare or fully qualified name in the snapshot.
func (idx *PeerIndex) Resolve(search string) (peerID, modelID string, found bool) {
	target, found := idx.routes[search]
	return target.PeerID, target.ModelID, found
}

// ValidatePeerNamespace ensures every configured peer model has an
// unambiguous, reserved fully qualified name.
func ValidatePeerNamespace(c Config) error {
	type peerTarget struct {
		peerID  string
		modelID string
	}

	fqnTargets := make(map[string]peerTarget)
	peerIDs := make([]string, 0, len(c.Peers))
	for peerID := range c.Peers {
		peerIDs = append(peerIDs, peerID)
	}
	sort.Strings(peerIDs)

	for _, peerID := range peerIDs {
		seen := make(map[string]struct{})
		for _, modelID := range c.Peers[peerID].LiteralModels() {
			if _, duplicate := seen[modelID]; duplicate {
				continue
			}
			seen[modelID] = struct{}{}

			fqn := PeerModelFQN(peerID, modelID)
			if existing, ok := fqnTargets[fqn]; ok {
				return fmt.Errorf(
					"peer model name %q is ambiguous between peers.%s model %q and peers.%s model %q",
					fqn, existing.peerID, existing.modelID, peerID, modelID,
				)
			}
			fqnTargets[fqn] = peerTarget{peerID: peerID, modelID: modelID}
		}
	}

	reserved := make([]string, 0, len(fqnTargets))
	for fqn := range fqnTargets {
		reserved = append(reserved, fqn)
	}
	sort.Strings(reserved)

	for _, fqn := range reserved {
		if _, ok := c.Models[fqn]; ok {
			return fmt.Errorf("model ID %q conflicts with fully qualified peer model name", fqn)
		}
		for modelID, model := range c.Models {
			for _, alias := range model.Aliases {
				if alias == fqn {
					return fmt.Errorf("model %s alias %q conflicts with fully qualified peer model name", modelID, fqn)
				}
			}
		}
		if _, ok := c.aliases[fqn]; ok {
			return fmt.Errorf("model alias %q conflicts with fully qualified peer model name", fqn)
		}
		if _, ok := c.Selectors[fqn]; ok {
			return fmt.Errorf("selector ID %q conflicts with fully qualified peer model name", fqn)
		}
		for profileID, profile := range c.Profiles {
			if _, ok := profile.Pins[fqn]; ok {
				return fmt.Errorf("profile %s pin %q conflicts with fully qualified peer model name", profileID, fqn)
			}
		}
	}

	return nil
}

func (c *PeerConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var probe rawPeerConfig
	if err := unmarshal(&probe); err != nil {
		return err
	}
	responseHeaderDefault := 60
	if u, err := url.Parse(probe.Proxy); err == nil && strings.EqualFold(u.Scheme, "tailcat") {
		// Tailcat peers can spend minutes loading a remote model before
		// sending response headers. Keep an explicit timeout bounded.
		responseHeaderDefault = 300
	}
	defaults := rawPeerConfig{
		Proxy:   "",
		ApiKey:  "",
		Filters: Filters{},

		// Mostly matches http.DefaultTransport. HTTP peers retain the 60s
		// response-header timeout from before PR #619.
		Timeouts: TimeoutsConfig{
			Connect:        30,
			KeepAlive:      30,
			ResponseHeader: responseHeaderDefault,
			TLSHandshake:   10,
			ExpectContinue: 1,
			IdleConn:       90,
		},
	}

	if err := unmarshal(&defaults); err != nil {
		return err
	}

	// Validate proxy is not empty
	if defaults.Proxy == "" {
		return fmt.Errorf("proxy is required")
	}
	// Validate proxy is a valid URL and store the parsed value
	parsedURL, err := url.Parse(defaults.Proxy)
	if err != nil {
		return fmt.Errorf("invalid peer proxy URL (%s): %w", defaults.Proxy, err)
	}
	defaults.ProxyURL = parsedURL
	if err := validatePeerTailcat(&defaults); err != nil {
		return err
	}
	if err := defaults.Timeouts.Validate(); err != nil {
		return err
	}

	if err := normalizePeerModels(&defaults); err != nil {
		return err
	}

	*c = PeerConfig(defaults)
	return nil
}
