package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/stretchr/testify/assert"
)

func TestAuth_ContextHas(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	assert.Nil(t, FromRequest(r))
	assert.False(t, Has(r, grant.Operator), "no identity")

	id := &Identity{}
	id.SetCredential(CredentialBearer)
	id.Grants().Set(grant.Model("m"))
	r = r.WithContext(NewContext(r.Context(), id))

	assert.Same(t, id, FromRequest(r))
	assert.Equal(t, CredentialBearer, FromRequest(r).Credential())
	assert.True(t, Has(r, grant.Model("m")))
	assert.False(t, Has(r, grant.Model("other")))
	assert.False(t, Has(r, grant.Operator))
}

func TestAuth_ContextSealsIdentity(t *testing.T) {
	id := &Identity{}
	NewContext(t.Context(), id)
	assert.Panics(t, func() { id.SetCredential(CredentialBasic) })
	assert.Panics(t, func() { id.Grants().Set(grant.Operator) })
}
