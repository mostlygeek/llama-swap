package auth

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
)

// hookAllow allows every request with full access. It is the chain used when
// neither auth nor apiKeys is configured.
type hookAllow struct{}

func newHookAllow(config.AuthHookSettings, Logger) (authorizer, error) {
	return hookAllow{}, nil
}

func (hookAllow) Auth(_ *http.Request, id *Identity) (Decision, error) {
	for _, g := range grant.FullAccess {
		id.Grants().Set(g)
	}
	return Allow, nil
}
