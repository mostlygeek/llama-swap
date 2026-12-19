package router

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

func canOverridePlacementGPU(r *http.Request) bool {
	return canSendPlacementHeaderFlag(r, auth.FlagGPU)
}

func canOverrideContextTokens(r *http.Request) bool {
	return canSendPlacementHeaderFlag(r, auth.FlagContextTokens)
}

func canSendPlacementHeaderFlag(r *http.Request, name string) bool {
	id := auth.FromRequest(r)
	return id != nil && id.Credential() != auth.CredentialNone && auth.Has(r, grant.AllowHeaderFlag(name))
}
