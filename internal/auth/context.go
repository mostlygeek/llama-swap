package auth

import (
	"context"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

type identityKey struct{}

// NewContext seals id and attaches it to ctx. The auth middleware calls it
// for the hook that allowed the request; tests call it to build an
// authenticated request. Once sealed, setting a credential or grant panics,
// so handlers can only read what the chain decided.
func NewContext(ctx context.Context, id *Identity) context.Context {
	id.sealed = true
	id.grants.Seal()
	return context.WithValue(ctx, identityKey{}, id)
}

// FromRequest returns the Identity of the hook that allowed r, or nil for a
// request that didn't go through the auth chain.
func FromRequest(r *http.Request) *Identity {
	id, _ := r.Context().Value(identityKey{}).(*Identity)
	return id
}

// Has reports whether r was granted g. A request without an Identity has no
// grants.
func Has(r *http.Request, g grant.Grant) bool {
	id := FromRequest(r)
	return id != nil && id.grants.Has(g)
}
