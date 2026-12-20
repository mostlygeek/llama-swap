package auth

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuth_ConstructorsMatchConfig(t *testing.T) {
	for _, name := range config.AuthHookNames() {
		assert.Contains(t, constructors, name, "config registers hook %q but auth has no constructor", name)
	}
	assert.Len(t, constructors, len(config.AuthHookNames()))
}

func TestAuth_NewHooksNamesByPosition(t *testing.T) {
	hooks, err := NewHooks([]config.AuthHook{
		{Use: config.AuthHookAPIKeys, Settings: &config.AuthAPIKeysSettings{Keys: []string{"k"}}},
		{Use: config.AuthHookAllow},
	}, nil)
	require.NoError(t, err)
	require.Len(t, hooks, 2)
	assert.Equal(t, "auth[0]:apiKeys", hooks[0].Name())
	assert.Equal(t, "auth[1]:allow", hooks[1].Name())
}

func TestAuth_Allow(t *testing.T) {
	hooks, err := NewHooks([]config.AuthHook{{Use: config.AuthHookAllow}}, nil)
	require.NoError(t, err)
	id := &Identity{}
	d, err := hooks[0].Auth(httptest.NewRequest(http.MethodGet, "/", nil), id)
	require.NoError(t, err)
	assert.Equal(t, Allow, d)
	assert.Equal(t, CredentialNone, id.Credential())
	assert.True(t, id.Grants().Has(grant.Operator))
	assert.True(t, id.Grants().Has(grant.Model("any")))
}

func TestAuth_Anonymous(t *testing.T) {
	hooks, err := NewHooks([]config.AuthHook{{
		Use:      config.AuthHookAnonymous,
		Settings: &config.AuthAnonymousSettings{Grants: grant.List{grant.Inference, grant.Model("small")}},
	}}, nil)
	require.NoError(t, err)
	for _, c := range []struct {
		name   string
		header http.Header
		want   Decision
	}{
		{"no credential", http.Header{}, Allow},
		{"bearer", http.Header{"Authorization": {"Bearer k"}}, Pass},
		{"basic", http.Header{"Authorization": {"Basic dTpr"}}, Pass},
		{"unknown scheme", http.Header{"Authorization": {"Token k"}}, Pass},
		{"x-api-key", http.Header{"X-Api-Key": {"k"}}, Pass},
		{"empty authorization", http.Header{"Authorization": {""}}, Pass},
		{"empty x-api-key", http.Header{"X-Api-Key": {""}}, Pass},
		{"empty then bearer", http.Header{"Authorization": {"", "Bearer k"}}, Pass},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header = c.header
		id := &Identity{}
		d, err := hooks[0].Auth(r, id)
		require.NoError(t, err, c.name)
		assert.Equal(t, c.want, d, c.name)
		if d == Allow {
			assert.Equal(t, CredentialNone, id.Credential())
			assert.Empty(t, id.Subject())
			assert.True(t, id.Grants().Has(grant.Model("small")))
			assert.False(t, id.Grants().Has(grant.Model("big")))
			assert.False(t, id.Grants().Has(grant.Operator))
		}
	}

	none, err := NewHooks([]config.AuthHook{{Use: config.AuthHookAnonymous, Settings: &config.AuthAnonymousSettings{}}}, nil)
	require.NoError(t, err)
	id := &Identity{}
	d, err := none[0].Auth(httptest.NewRequest(http.MethodGet, "/", nil), id)
	require.NoError(t, err)
	assert.Equal(t, Allow, d)
	assert.False(t, id.Grants().Has(grant.Inference))
}

func TestAuth_APIKeys(t *testing.T) {
	hooks, err := NewHooks([]config.AuthHook{{
		Use:      config.AuthHookAPIKeys,
		Settings: &config.AuthAPIKeysSettings{Keys: []string{"key1", "key2"}},
	}}, nil)
	require.NoError(t, err)
	h := hooks[0]

	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:key2"))
	cases := []struct {
		name       string
		header     string
		value      string
		want       Decision
		credential Credential
	}{
		{"bearer", "Authorization", "Bearer key1", Allow, CredentialBearer},
		{"basic password", "Authorization", basic, Allow, CredentialBasic},
		{"x-api-key", "x-api-key", "key2", Allow, CredentialHeader},
		{"unknown key", "Authorization", "Bearer nope", Deny, CredentialNone},
		{"key prefix", "Authorization", "Bearer key", Deny, CredentialNone},
		{"no key", "", "", Pass, CredentialNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if c.header != "" {
				r.Header.Set(c.header, c.value)
			}
			id := &Identity{}
			d, err := h.Auth(r, id)
			require.NoError(t, err)
			assert.Equal(t, c.want, d)
			assert.Equal(t, c.credential, id.Credential())
			assert.Equal(t, c.want == Allow, id.Grants().Has(grant.Operator), "full access only on allow")
		})
	}
}
