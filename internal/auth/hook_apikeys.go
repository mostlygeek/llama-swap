package auth

import (
	"crypto/subtle"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// hookAPIKeys allows a request whose API key is one of the configured keys,
// with full access.
type hookAPIKeys struct {
	keys keySet
}

func newHookAPIKeys(s config.AuthHookSettings, _ Logger) (authorizer, error) {
	settings := s.(*config.AuthAPIKeysSettings)
	return hookAPIKeys{keys: keySet(settings.Keys)}, nil
}

func (h hookAPIKeys) Auth(r *http.Request, id *Identity) (Decision, error) {
	d := h.keys.check(r, id)
	if d == Allow {
		for _, g := range grant.FullAccess {
			id.Grants().Set(g)
		}
	}
	return d, nil
}

// keySet is a list of accepted API keys.
type keySet []string

// check allows the request when its API key is in the set and records where
// the key came from. A request without a key is passed, one with an unknown
// key denied.
func (ks keySet) check(r *http.Request, id *Identity) Decision {
	key, src := swaputil.ExtractAPIKeyWithSource(r)
	if key == "" {
		return Pass
	}
	match := false
	for _, k := range ks {
		// Compare against every key so the time taken doesn't reveal which
		// one, or how much of one, matched.
		if subtle.ConstantTimeCompare([]byte(key), []byte(k)) == 1 {
			match = true
		}
	}
	if !match {
		return Deny
	}
	id.SetCredential(credentialFrom(src))
	return Allow
}
