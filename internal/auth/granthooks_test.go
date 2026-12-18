package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mustGrantHooks loads a grants list from YAML the way config.Load does and
// builds it.
func mustGrantHooks(t *testing.T, src string) []GrantHook {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(src))
	require.NoError(t, err)
	hooks, err := NewGrantHooks(cfg.Grants)
	require.NoError(t, err)
	return hooks
}

func grantRequest(remote, subject string, headers ...string) (*http.Request, *Identity) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	id := &Identity{}
	id.SetSubject(subject)
	return r, id
}

func TestAuth_GrantHooksNamedByPosition(t *testing.T) {
	hooks := mustGrantHooks(t, `
grants:
  - use: sourceIP
    settings: {cidrs: [10.0.0.0/8]}
    grants: [operator]
  - use: keyName
    settings: {names: [a]}
    grants: [operator]
`)
	require.Len(t, hooks, 2)
	assert.Equal(t, "grants[0]:sourceIP", hooks[0].Name())
	assert.Equal(t, "grants[1]:keyName", hooks[1].Name())
}

func TestAuth_GrantHookSourceIP(t *testing.T) {
	h := mustGrantHooks(t, `
grants:
  - use: sourceIP
    settings: {cidrs: [192.168.1.0/24, "fd00::/8", 127.0.0.1/32]}
    grants: [operator]
`)[0]
	for _, c := range []struct {
		remote string
		want   bool
	}{
		{"192.168.1.20:5000", true},
		{"192.168.2.20:5000", false},
		{"[fd00::1]:5000", true},
		{"[fe80::1%eth0]:5000", false},
		{"[::ffff:127.0.0.1]:5000", true},
		{"127.0.0.1", true},
		{"@", false},
		{"", false},
	} {
		r, id := grantRequest(c.remote, "")
		r.Header.Set("X-Forwarded-For", "192.168.1.20")
		bag, err := h.Grants(r, id)
		require.NoError(t, err)
		assert.Equal(t, c.want, bag.Has(grant.Operator), c.remote)
	}
}

func TestAuth_GrantHookKeyName(t *testing.T) {
	h := mustGrantHooks(t, `
grants:
  - use: keyName
    settings: {names: ["ci-*", assistant]}
    grants: [operator]
`)[0]
	for subject, want := range map[string]bool{
		"ci-runner": true,
		"ci-":       true,
		"assistant": true,
		"assist":    false,
		"":          false,
	} {
		r, id := grantRequest("10.0.0.1:1", subject)
		bag, err := h.Grants(r, id)
		require.NoError(t, err)
		assert.Equal(t, want, bag.Has(grant.Operator), subject)
	}
}

func TestAuth_GrantHookTailcatNode(t *testing.T) {
	alice := "nodekey:" + strings.Repeat("ab", 32)
	bob := "nodekey:" + strings.Repeat("cd", 32)
	hooks := mustGrantHooks(t, `
grants:
  - use: tailcatNode
    settings: {nodes: [`+alice+`]}
    grants: [operator]
  - use: tailcatNode
    settings: {nodes: ["*"]}
    grants: [upstream]
`)
	for _, c := range []struct {
		node             string
		operator, anyone bool
	}{
		{alice, true, true},
		{bob, false, true},
		{"", false, false}, // not a Tailcat request, even for "*"
	} {
		r, id := grantRequest("10.0.0.1:1", "")
		id.SetTailcatNode(c.node)
		bag, err := hooks[0].Grants(r, id)
		require.NoError(t, err)
		assert.Equal(t, c.operator, bag.Has(grant.Operator), c.node)
		bag, err = hooks[1].Grants(r, id)
		require.NoError(t, err)
		assert.Equal(t, c.anyone, bag.Has(grant.Upstream), c.node)
	}
}

func TestAuth_GrantHookHeader(t *testing.T) {
	hooks := mustGrantHooks(t, `
grants:
  - use: header
    settings: {name: x-team}
    grants: [operator]
  - use: header
    settings: {name: X-Team, values: [research, ops]}
    grants: [upstream]
`)
	for _, c := range []struct {
		headers          []string
		present, valueOK bool
	}{
		{nil, false, false},
		{[]string{"X-Team", "sales"}, true, false},
		{[]string{"X-Team", "research"}, true, true},
		{[]string{"x-team", "sales", "X-Team", "ops"}, true, true},
		{[]string{"X-Team", "Research"}, true, false},
	} {
		r, id := grantRequest("10.0.0.1:1", "", c.headers...)
		present, err := hooks[0].Grants(r, id)
		require.NoError(t, err)
		valued, err := hooks[1].Grants(r, id)
		require.NoError(t, err)
		assert.Equal(t, c.present, present.Has(grant.Operator), "%v", c.headers)
		assert.Equal(t, c.valueOK, valued.Has(grant.Upstream), "%v", c.headers)
	}
}

func TestAuth_GrantHookHeaderHost(t *testing.T) {
	h := mustGrantHooks(t, `
grants:
  - use: rules
    settings:
      rules:
        - when: "header(Host, llama.lan:8080)"
          grants: [operator]
`)[0]
	r, id := grantRequest("10.0.0.1:1", "")
	r.Host = "llama.lan:8080"
	bag, err := h.Grants(r, id)
	require.NoError(t, err)
	assert.True(t, bag.Has(grant.Operator))

	r.Host = "public.example.com"
	bag, err = h.Grants(r, id)
	require.NoError(t, err)
	assert.Nil(t, bag)
}

func TestAuth_StripUngrantedHeaderFlags(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("X-Llama-Swap-No-Capture", "true")
	r.Header.Set("X-Llama-Swap-Priority", "high")
	r.Header.Set("X-Llama-Swap-UI", "1")
	r.Header.Set("X-Other", "kept")
	id := &Identity{}
	id.Grants().Set(grant.AllowHeaderFlag("priority"))
	r = r.WithContext(NewContext(r.Context(), id))

	StripUngrantedHeaderFlags(r)

	assert.Empty(t, r.Header.Get("X-Llama-Swap-No-Capture"), "ungranted flag is removed")
	assert.Equal(t, "high", r.Header.Get("X-Llama-Swap-Priority"), "granted flag stays")
	assert.Equal(t, "1", r.Header.Get("X-Llama-Swap-UI"), "not a flag")
	assert.Equal(t, "kept", r.Header.Get("X-Other"))
}

func TestAuth_GrantHookRules(t *testing.T) {
	h := mustGrantHooks(t, `
grants:
  - use: rules
    settings:
      rules:
        - when: "sourceIP(10.0.0.0/8) & (keyName(ci-*) | header(X-CI, yes))"
          grants:
            - allowHeaderFlag: no-capture
        - when: "keyName(ci-*)"
          grants: [operator]
        - when: "sourceIP(192.168.0.0/16)"
          grants: [upstream]
`)[0]

	r, id := grantRequest("10.1.2.3:1", "ci-runner")
	bag, err := h.Grants(r, id)
	require.NoError(t, err)
	assert.True(t, bag.Has(grant.AllowHeaderFlag("no-capture")), "both rules match and merge")
	assert.True(t, bag.Has(grant.Operator))
	assert.False(t, bag.Has(grant.Upstream))

	r, id = grantRequest("10.1.2.3:1", "", "X-CI", "yes")
	bag, err = h.Grants(r, id)
	require.NoError(t, err)
	assert.True(t, bag.Has(grant.AllowHeaderFlag("no-capture")))
	assert.False(t, bag.Has(grant.Operator))

	r, id = grantRequest("172.16.0.1:1", "ci-runner")
	bag, err = h.Grants(r, id)
	require.NoError(t, err)
	assert.False(t, bag.Has(grant.AllowHeaderFlag("no-capture")), "and needs both sides")
	assert.True(t, bag.Has(grant.Operator))

	r, id = grantRequest("172.16.0.1:1", "other")
	bag, err = h.Grants(r, id)
	require.NoError(t, err)
	assert.Nil(t, bag, "no match adds nothing")
}

func TestAuth_GrantHookSharedBagsStayUnchanged(t *testing.T) {
	h := mustGrantHooks(t, `
grants:
  - use: rules
    settings:
      rules:
        - when: "keyName(a)"
          grants: [operator]
        - when: "keyName(*)"
          grants: [upstream]
`)[0]
	r, id := grantRequest("10.0.0.1:1", "a")
	both, err := h.Grants(r, id)
	require.NoError(t, err)
	assert.True(t, both.Has(grant.Operator) && both.Has(grant.Upstream))

	r, id = grantRequest("10.0.0.1:1", "b")
	one, err := h.Grants(r, id)
	require.NoError(t, err)
	assert.False(t, one.Has(grant.Operator), "merging for one request must not widen another's")
}

func TestAuth_HeaderFlag(t *testing.T) {
	request := func(value string, grants ...grant.Grant) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if value != "" {
			r.Header.Set("X-Llama-Swap-No-Capture", value)
		}
		id := &Identity{}
		for _, g := range grants {
			id.Grants().Set(g)
		}
		return r.WithContext(NewContext(r.Context(), id))
	}
	allowed := grant.AllowHeaderFlag("no-*")

	assert.True(t, HeaderFlagTrue(request("1", allowed), FlagNoCapture))
	assert.True(t, HeaderFlagTrue(request("true", allowed), FlagNoCapture))
	assert.False(t, HeaderFlagTrue(request("false", allowed), FlagNoCapture))
	assert.False(t, HeaderFlagTrue(request("maybe", allowed), FlagNoCapture))
	assert.False(t, HeaderFlagTrue(request("", allowed), FlagNoCapture), "header not sent")
	assert.False(t, HeaderFlagTrue(request("1"), FlagNoCapture), "grant not held")
	assert.False(t, HeaderFlagTrue(request("1", grant.AllowHeaderFlag("priority")), FlagNoCapture))
	assert.True(t, HeaderFlagTrue(request("1", grant.FullAccess...), FlagNoCapture), "full access allows every flag")
	assert.False(t, HeaderFlagTrue(httptest.NewRequest(http.MethodGet, "/", nil), FlagNoCapture), "no identity")

	v, ok := HeaderFlag(request("yes", allowed), FlagNoCapture)
	assert.True(t, ok)
	assert.Equal(t, "yes", v)
}
