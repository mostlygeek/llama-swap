package config

import (
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_GrantHooksLoad(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
grants:
  - use: sourceIP
    settings:
      cidrs: ["192.168.1.0/24", "fd00::/8"]
    grants: [operator]
  - use: keyName
    settings:
      names: ["ci-*"]
    grants:
      - allowHeaderFlag: no-capture
  - use: header
    settings:
      name: X-Team
      values: [research]
    grants:
      - model: "research/**"
  - use: rules
    settings:
      rules:
        - when: "sourceIP(10.0.0.0/8) & (keyName(ci-*) | header(X-Team))"
          grants: [inference]
`))
	require.NoError(t, err)
	require.Len(t, cfg.Grants, 4)

	assert.Equal(t, &GrantSourceIPSettings{CIDRs: []string{"192.168.1.0/24", "fd00::/8"}}, cfg.Grants[0].Settings)
	assert.Equal(t, grant.List{grant.Operator}, cfg.Grants[0].Grants)

	assert.Equal(t, &GrantKeyNameSettings{Names: []string{"ci-*"}}, cfg.Grants[1].Settings)
	assert.Equal(t, "allowHeaderFlag", cfg.Grants[1].Grants[0].Name())

	assert.Equal(t, &GrantHeaderSettings{Name: "X-Team", Values: []string{"research"}}, cfg.Grants[2].Settings)

	rules := cfg.Grants[3].Settings.(*GrantRulesSettings)
	assert.Empty(t, cfg.Grants[3].Grants)
	require.Len(t, rules.Rules, 1)
	root := rules.Rules[0].When.Root
	require.Equal(t, GrantAnd, root.Op)
	require.Len(t, root.Kids, 2)
	assert.Equal(t, &GrantSourceIPSettings{CIDRs: []string{"10.0.0.0/8"}}, root.Kids[0].Cond)
	or := root.Kids[1]
	require.Equal(t, GrantOr, or.Op)
	assert.Equal(t, &GrantKeyNameSettings{Names: []string{"ci-*"}}, or.Kids[0].Cond)
	assert.Equal(t, &GrantHeaderSettings{Name: "X-Team", Values: []string{}}, or.Kids[1].Cond)
}

func TestConfig_GrantHooksRedactedYAMLRoundTrips(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
grants:
  - use: keyName
    settings:
      names: ["ci-*"]
    grants:
      - operator
      - model: "qwen*"
  - use: rules
    settings:
      rules:
        - when: "keyName(a) | keyName(b)"
          grants: [inference]
`))
	require.NoError(t, err)
	out, found, err := cfg.RedactedYAML("grants")
	require.NoError(t, err)
	require.True(t, found)

	again, err := LoadConfigFromReader(strings.NewReader("grants:\n" + indent(out)))
	require.NoError(t, err, out)
	assert.Equal(t, cfg.Grants, again.Grants)
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestConfig_GrantHooksLoadErrors(t *testing.T) {
	for _, c := range []struct{ name, yaml, want string }{
		{"unknown hook", "grants:\n  - use: geoip\n    settings: {}\n", `unknown grant hook "geoip", valid hooks are: header, keyName, rules, sourceIP, tailcatNode`},
		{"missing use", "grants:\n  - settings: {}\n", "grant hook is missing `use`"},
		{"missing settings", "grants:\n  - use: sourceIP\n    grants: [operator]\n", `grant hook "sourceIP" needs settings`},
		{"unknown key", "grants:\n  - use: sourceIP\n    when: x\n", "unknown grant hook key"},
		{"grants inside settings", "grants:\n  - use: sourceIP\n    settings: {cidrs: [10.0.0.0/8], grants: [operator]}\n", "field grants not found"},
		{"no cidrs", "grants:\n  - use: sourceIP\n    settings: {}\n    grants: [operator]\n", "grants[0] (sourceIP): settings.cidrs: at least one CIDR is required"},
		{"bad cidr", "grants:\n  - use: sourceIP\n    settings: {cidrs: [10.0.0.1]}\n    grants: [operator]\n", `settings.cidrs[0]: "10.0.0.1" is not a CIDR`},
		{"mapped cidr", "grants:\n  - use: sourceIP\n    settings: {cidrs: [\"::ffff:10.0.0.0/104\"]}\n    grants: [operator]\n", "is an IPv4-mapped IPv6 CIDR; use the IPv4 form"},
		{"mapped cidr in rules", "grants:\n  - use: rules\n    settings: {rules: [{when: \"sourceIP(::ffff:10.0.0.0/104)\", grants: [operator]}]}\n", "is an IPv4-mapped IPv6 CIDR"},
		{"no grants", "grants:\n  - use: sourceIP\n    settings: {cidrs: [10.0.0.0/8]}\n", "grants[0] (sourceIP): grants: at least one grant is required"},
		{"root", "grants:\n  - use: sourceIP\n    settings: {cidrs: [10.0.0.0/8]}\n    grants: [inference, root]\n", `grant "root" was removed`},
		{"unknown grant", "grants:\n  - use: sourceIP\n    settings: {cidrs: [10.0.0.0/8]}\n    grants: [admin]\n", "unknown grant, valid grants are"},
		{"no names", "grants:\n  - use: keyName\n    settings: {names: []}\n    grants: [operator]\n", "settings.names: at least one name is required"},
		{"bad name pattern", "grants:\n  - use: keyName\n    settings: {names: [\"ci-[\"]}\n    grants: [operator]\n", "settings.names[0]"},
		{"no nodes", "grants:\n  - use: tailcatNode\n    settings: {nodes: []}\n    grants: [operator]\n", "settings.nodes: at least one node key is required"},
		{"bad node", "grants:\n  - use: tailcatNode\n    settings: {nodes: [\"nodekey:zz\"]}\n    grants: [operator]\n", "settings.nodes[0]: must be a full canonical nodekey"},
		{"bad node in rules", "grants:\n  - use: rules\n    settings: {rules: [{when: \"tailcatNode(abc)\", grants: [operator]}]}\n", "tailcatNode: nodes[0]: must be a full canonical nodekey"},
		{"no header name", "grants:\n  - use: header\n    settings: {values: [a]}\n    grants: [operator]\n", "settings.name: a header name is required"},
		{"bad header name", "grants:\n  - use: header\n    settings: {name: \"X Team\"}\n    grants: [operator]\n", "is not a valid header name"},
		{"no rules", "grants:\n  - use: rules\n    settings: {rules: []}\n", "settings.rules: at least one rule is required"},
		{"rules with hook grants", "grants:\n  - use: rules\n    settings: {rules: [{when: \"keyName(a)\", grants: [operator]}]}\n    grants: [operator]\n", "grants[0] (rules): grants: leave empty; each rule lists its own grants"},
		{"rule without when", "grants:\n  - use: rules\n    settings: {rules: [{grants: [operator]}]}\n", "settings.rules[0].when: an expression is required"},
		{"rule without grants", "grants:\n  - use: rules\n    settings: {rules: [{when: \"keyName(a)\"}]}\n", "settings.rules[0].grants: at least one grant is required"},
		{"rule grants root", "grants:\n  - use: rules\n    settings: {rules: [{when: \"keyName(a)\", grants: [root]}]}\n", `grant "root" was removed`},
		{"rule unknown key", "grants:\n  - use: rules\n    settings: {rules: [{whn: \"keyName(a)\", grants: [operator]}]}\n", "field whn not found"},
		{"bad expression", "grants:\n  - use: rules\n    settings: {rules: [{when: \"keyName(a) &\", grants: [operator]}]}\n", "when: col 13: expression ends early"},
	} {
		_, err := LoadConfigFromReader(strings.NewReader(c.yaml))
		if assert.Error(t, err, c.name) {
			assert.Contains(t, err.Error(), c.want, c.name)
		}
	}
}

func TestConfig_GrantExpr(t *testing.T) {
	t.Run("precedence: & binds tighter than |", func(t *testing.T) {
		n, err := ParseGrantExpr("keyName(a) | keyName(b) & keyName(c)")
		require.NoError(t, err)
		require.Equal(t, GrantOr, n.Op)
		assert.Equal(t, GrantCond, n.Kids[0].Op)
		assert.Equal(t, GrantAnd, n.Kids[1].Op)
	})

	t.Run("chains flatten", func(t *testing.T) {
		n, err := ParseGrantExpr("keyName(a) & keyName(b) & keyName(c)")
		require.NoError(t, err)
		assert.Equal(t, GrantAnd, n.Op)
		assert.Len(t, n.Kids, 3)
	})

	t.Run("arguments", func(t *testing.T) {
		n, err := ParseGrantExpr(`sourceIP( 10.0.0.0/8 , fd00::/8 )`)
		require.NoError(t, err)
		assert.Equal(t, &GrantSourceIPSettings{CIDRs: []string{"10.0.0.0/8", "fd00::/8"}}, n.Cond)

		n, err = ParseGrantExpr(`header(X-Team, "a, b", "say \"hi\"", a & b)`)
		require.NoError(t, err)
		assert.Equal(t, &GrantHeaderSettings{Name: "X-Team", Values: []string{"a, b", `say "hi"`, "a & b"}}, n.Cond)
	})

	for _, c := range []struct{ src, want string }{
		{"", "expression is empty"},
		{"   ", "expression is empty"},
		{"keyName", "col 8: expected ( after keyName"},
		{"keyName()", "col 1: keyName needs at least one argument"},
		{"keyName(a", "col 10: expected , or ) after an argument"},
		{"keyName(a,)", "col 11: empty argument"},
		{`keyName("a)`, "unterminated quoted argument"},
		{`keyName("a" b)`, "col 13: expected , or ) after an argument"},
		{"geoip(us)", `col 1: unknown condition "geoip", valid conditions are: header, keyName, sourceIP, tailcatNode`},
		{"rules(x)", `unknown condition "rules"`},
		{"keyName(a) keyName(b)", `col 12: unexpected 'k', expected & or |`},
		{"(keyName(a)", "col 12: expected )"},
		{"!keyName(a)", `col 1: unexpected '!'`},
		{"keyName(a) & ", "col 14: expression ends early"},
		{"sourceIP(10.0.0.1)", `col 1: sourceIP: cidrs[0]: "10.0.0.1" is not a CIDR`},
		{"header(X Team)", "col 1: header: name:"},
	} {
		_, err := ParseGrantExpr(c.src)
		if assert.Error(t, err, c.src) {
			assert.Contains(t, err.Error(), c.want, c.src)
		}
	}
}

func TestConfig_GrantHooksRedactHeaderValues(t *testing.T) {
	cfg, err := LoadConfigFromReader(strings.NewReader(`
grants:
  - use: header
    settings:
      name: X-Proxy-Token
      values: [hunter2-proxy]
    grants: [operator]
  - use: rules
    settings:
      rules:
        - when: "keyName(ci-*) & (header(X-Proxy-Token, hunter2-proxy) | sourceIP(10.0.0.0/8))"
          grants: [inference]
`))
	require.NoError(t, err)
	out, found, err := cfg.RedactedYAML("grants")
	require.NoError(t, err)
	require.True(t, found)
	assert.NotContains(t, out, "hunter2-proxy")
	assert.Contains(t, out, "X-Proxy-Token")
	assert.Contains(t, out, RedactedPlaceholder)
	assert.Contains(t, out, "keyName(ci-*) & (header(X-Proxy-Token, [REDACTED]) | sourceIP(10.0.0.0/8))")

	assert.Equal(t, []string{"hunter2-proxy"}, cfg.Grants[0].Settings.(*GrantHeaderSettings).Values, "the loaded config is unchanged")
}

func TestConfig_GrantExprRenderRoundTrips(t *testing.T) {
	for _, src := range []string{
		"keyName(a)",
		"keyName(a, b) | sourceIP(10.0.0.0/8) & header(X-A)",
		"(keyName(a) | keyName(b)) & header(X-A, \"x, y\", \"q\\\"t\", \" pad \")",
		"keyName(a) & (keyName(b) | (keyName(c) & keyName(d)))",
		"keyName(a) & tailcatNode(nodekey:" + strings.Repeat("ab", 32) + ", *)",
	} {
		n, err := ParseGrantExpr(src)
		require.NoError(t, err, src)
		again, err := ParseGrantExpr(n.render(false))
		require.NoError(t, err, n.render(false))
		assert.Equal(t, n, again, src)
	}
}
