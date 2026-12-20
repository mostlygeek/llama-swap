package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/stretchr/testify/require"
)

type contextHeaderCaptureProcess struct {
	*fakeProcess
	contextHeader string
}

func (p *contextHeaderCaptureProcess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.contextHeader = r.Header.Get(contextTokensHeader)
	p.fakeProcess.ServeHTTP(w, r)
}

func contextOverrideRequest(values ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for _, value := range values {
		r.Header.Add(contextTokensHeader, value)
	}
	return r
}

func contextOverrideIdentity(r *http.Request, credential auth.Credential, grants ...grant.Grant) *http.Request {
	id := &auth.Identity{}
	id.SetCredential(credential)
	for _, g := range grants {
		id.Grants().Set(g)
	}
	return r.WithContext(auth.NewContext(r.Context(), id))
}

func TestRouterPlacement_PlacementContextOverride(t *testing.T) {
	const maxTokens = 65536
	credentialWithContextGrant := func(values ...string) *http.Request {
		return contextOverrideIdentity(contextOverrideRequest(values...), auth.CredentialBearer, grant.AllowHeaderFlag(auth.FlagContextTokens))
	}

	for _, tc := range []struct {
		name       string
		request    *http.Request
		maxTokens  int
		wantTokens int
		wantErr    string
	}{
		{name: "missing header", request: contextOverrideRequest(), maxTokens: maxTokens},
		{name: "empty header", request: contextOverrideRequest(""), maxTokens: maxTokens},
		{name: "no identity", request: contextOverrideRequest("1024"), maxTokens: maxTokens, wantErr: "credential"},
		{name: "anonymous flag grant", request: contextOverrideIdentity(contextOverrideRequest("1024"), auth.CredentialNone, grant.AllowHeaderFlag(auth.FlagContextTokens)), maxTokens: maxTokens, wantErr: "credential"},
		{name: "model grant only", request: contextOverrideIdentity(contextOverrideRequest("1024"), auth.CredentialBearer, grant.Model("m")), maxTokens: maxTokens, wantErr: "allowHeaderFlag"},
		{name: "credential with flag grant", request: credentialWithContextGrant("65536"), maxTokens: maxTokens, wantTokens: 65536},
		{name: "credential with flag grant smallest", request: contextOverrideIdentity(contextOverrideRequest("1"), auth.CredentialHeader, grant.AllowHeaderFlag(auth.FlagContextTokens)), maxTokens: maxTokens, wantTokens: 1},
		{name: "disabled", request: credentialWithContextGrant("1024"), maxTokens: 0, wantErr: "not enabled"},
		{name: "negative maximum", request: credentialWithContextGrant("1024"), maxTokens: -1, wantErr: "not enabled"},
		{name: "zero", request: credentialWithContextGrant("0"), maxTokens: maxTokens, wantErr: "positive"},
		{name: "letters", request: credentialWithContextGrant("12k"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "fraction", request: credentialWithContextGrant("1.5"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "sign", request: credentialWithContextGrant("+1"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "negative", request: credentialWithContextGrant("-1"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "leading space", request: credentialWithContextGrant(" 1"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "trailing space", request: credentialWithContextGrant("1 "), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "comma list", request: credentialWithContextGrant("1,2"), maxTokens: maxTokens, wantErr: "decimal"},
		{name: "overflow", request: credentialWithContextGrant("999999999999999999999999999"), maxTokens: maxTokens, wantErr: "range"},
		{name: "oversize", request: credentialWithContextGrant("65537"), maxTokens: maxTokens, wantErr: "maximum"},
		{name: "duplicate", request: credentialWithContextGrant("1024", "2048"), maxTokens: maxTokens, wantErr: "once"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tokens, err := placementContextRequest(tc.request, tc.maxTokens)
			require.Empty(t, tc.request.Header.Values(contextTokensHeader), "the override header must be consumed before forwarding")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Zero(t, tokens)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantTokens, tokens)
		})
	}
}

func TestRouterLegacy_PreservesContextHeaderForUpstream(t *testing.T) {
	proc := &contextHeaderCaptureProcess{fakeProcess: newFakeProcess("m")}
	proc.markReady()
	conf := config.Config{
		Routing: groupRouting(map[string]config.GroupConfig{
			"g": {Swap: true, Members: []string{"m"}},
		}),
		Models: map[string]config.ModelConfig{"m": {}},
	}
	router := newTestGroup(t, conf, map[string]process.Process{"m": proc})

	request := newRequest("m")
	request.Header.Set(contextTokensHeader, "8192")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "8192", proc.contextHeader, "legacy routers should forward the uninterpreted header")
}
