package server

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

// The grant checks this package makes. Each answers one question about a
// request and fails closed: anything it can't answer is false.

// canAccessRoute reports whether r holds the access grant a route needs.
func canAccessRoute(r *http.Request, need grant.Grant) bool {
	return auth.Has(r, need)
}

// canUseModel reports whether r may use modelID, the fully qualified ID
// Server.route checks: aliases, selectors and profiles already applied.
func canUseModel(r *http.Request, modelID string) bool {
	return auth.Has(r, grant.Model(modelID))
}

// canSkipCaptures reports whether r and its response must be kept out of
// the capture store: it holds skipCapture, or sent the no-capture header
// flag with the grant for it.
func canSkipCaptures(r *http.Request) bool {
	return auth.Has(r, grant.SkipCapture) || auth.HeaderFlagTrue(r, auth.FlagNoCapture)
}
