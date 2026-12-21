package auth

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
)

// hookAnonymous allows a request that carries no credential at all and gives
// it the configured grants. A request with an Authorization or x-api-key
// header, even one no hook accepts, is not anonymous: it passes, so a wrong
// key is refused instead of quietly getting the anonymous grants.
type hookAnonymous struct {
	grants grant.List
}

func newHookAnonymous(s config.AuthHookSettings, _ Logger) (authorizer, error) {
	return hookAnonymous{grants: s.(*config.AuthAnonymousSettings).Grants}, nil
}

func (h hookAnonymous) Auth(r *http.Request, id *Identity) (Decision, error) {
	// Presence, not value: a client whose key variable is unset sends an empty
	// header, and Get would also miss a second value after an empty one.
	if len(r.Header.Values("Authorization")) > 0 || len(r.Header.Values("X-Api-Key")) > 0 {
		return Pass, nil
	}
	for _, g := range h.grants {
		id.Grants().Set(g)
	}
	return Allow, nil
}
