package config

import (
	"fmt"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/tailcat"
	"gopkg.in/yaml.v3"
)

// GrantHookName is the value of a grant hook's `use` key.
type GrantHookName string

const (
	GrantHookSourceIP GrantHookName = "sourceIP"
	GrantHookKeyName  GrantHookName = "keyName"
	GrantHookHeader   GrantHookName = "header"
	GrantHookTailcat  GrantHookName = "tailcatNode"
	GrantHookRules    GrantHookName = "rules"
)

// GrantHook is one entry of the top-level grants list. Every entry runs on a
// request the auth chain allowed, and each one that matches adds Grants. A
// rules hook has no Grants of its own: each of its rules has them.
type GrantHook struct {
	Use      GrantHookName `yaml:"use"`
	Settings GrantSettings `yaml:"settings"`
	Grants   grant.List    `yaml:"grants,omitempty"`
}

// GrantSettings is one grant hook's settings. The concrete type depends on
// the hook's Use; see grantHookSettings.
type GrantSettings interface {
	Validate() error
}

// grantHookSettings maps each grant hook to a constructor for its settings.
// Adding a hook means adding a line here, usually one in grantConditions,
// and a matching case in internal/auth.
var grantHookSettings = map[GrantHookName]func() GrantSettings{
	GrantHookSourceIP: func() GrantSettings { return &GrantSourceIPSettings{} },
	GrantHookKeyName:  func() GrantSettings { return &GrantKeyNameSettings{} },
	GrantHookHeader:   func() GrantSettings { return &GrantHeaderSettings{} },
	GrantHookTailcat:  func() GrantSettings { return &GrantTailcatNodeSettings{} },
	GrantHookRules:    func() GrantSettings { return &GrantRulesSettings{} },
}

// grantConditions maps a function name in a rules expression to the
// settings it builds from its arguments. Each is also a hook of the same
// name.
var grantConditions = map[GrantHookName]func(args []string) GrantSettings{
	GrantHookSourceIP: func(args []string) GrantSettings { return &GrantSourceIPSettings{CIDRs: args} },
	GrantHookKeyName:  func(args []string) GrantSettings { return &GrantKeyNameSettings{Names: args} },
	GrantHookHeader: func(args []string) GrantSettings {
		return &GrantHeaderSettings{Name: args[0], Values: args[1:]}
	},
	GrantHookTailcat: func(args []string) GrantSettings { return &GrantTailcatNodeSettings{Nodes: args} },
}

func joinGrantHookNames[V any](m map[GrantHookName]V) string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, string(name))
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// GrantSourceIPSettings matches when the direct peer's address is in one of
// CIDRs. It reads the connection's address, not X-Forwarded-For.
type GrantSourceIPSettings struct {
	CIDRs []string `yaml:"cidrs"`
}

func (s *GrantSourceIPSettings) Validate() error {
	if len(s.CIDRs) == 0 {
		return fmt.Errorf("cidrs: at least one CIDR is required")
	}
	for i, c := range s.CIDRs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return fmt.Errorf("cidrs[%d]: %q is not a CIDR like 192.168.1.0/24 or fd00::/8", i, c)
		}
		// Peer addresses are unmapped before matching, so a mapped prefix
		// would never match.
		if p.Addr().Is4In6() {
			return fmt.Errorf("cidrs[%d]: %q is an IPv4-mapped IPv6 CIDR; use the IPv4 form, e.g. 10.0.0.0/8", i, c)
		}
	}
	return nil
}

// Prefixes returns CIDRs parsed. Call it only after Validate.
func (s *GrantSourceIPSettings) Prefixes() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(s.CIDRs))
	for _, c := range s.CIDRs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// GrantKeyNameSettings matches when the auth hook that allowed the request
// named its subject, such as an authFile key's name, and the name matches one
// of Names. In a pattern, * matches any run of characters.
type GrantKeyNameSettings struct {
	Names []string `yaml:"names"`
}

func (s *GrantKeyNameSettings) Validate() error {
	if len(s.Names) == 0 {
		return fmt.Errorf("names: at least one name is required")
	}
	for i, n := range s.Names {
		if n == "" {
			return fmt.Errorf("names[%d]: cannot be empty", i)
		}
		if _, err := path.Match(n, ""); err != nil {
			return fmt.Errorf("names[%d]: %q is not a valid pattern", i, n)
		}
	}
	return nil
}

// headerName is an HTTP field name (RFC 9110 token).
var headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// GrantHeaderSettings matches when the request has header Name and, when
// Values is set, one of its values equals one of Values. Clients choose their
// own headers, so it only means something behind a proxy that sets or strips
// the header.
type GrantHeaderSettings struct {
	Name   string   `yaml:"name"`
	Values []string `yaml:"values,omitempty"`
}

func (s *GrantHeaderSettings) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("name: a header name is required")
	}
	if !headerName.MatchString(s.Name) {
		return fmt.Errorf("name: %q is not a valid header name", s.Name)
	}
	return nil
}

// GrantTailcatNodeSettings matches a request that arrived over the Tailcat
// listener from one of Nodes, the client node keys Tailcat authenticated.
// TailcatAllowAll matches every Tailcat client.
type GrantTailcatNodeSettings struct {
	Nodes []string `yaml:"nodes"`
}

func (s *GrantTailcatNodeSettings) Validate() error {
	if len(s.Nodes) == 0 {
		return fmt.Errorf("nodes: at least one node key is required")
	}
	for i, n := range s.Nodes {
		if n == TailcatAllowAll {
			continue
		}
		canonical, err := tailcat.ValidateNodePublic(n)
		if err != nil || canonical != n {
			return fmt.Errorf("nodes[%d]: must be a full canonical nodekey: public key or \"*\"", i)
		}
	}
	return nil
}

// GrantRulesSettings are the settings of the rules hook.
type GrantRulesSettings struct {
	Rules []GrantRule `yaml:"rules"`
}

// GrantRule adds Grants to a request When its expression is true.
type GrantRule struct {
	When   GrantExpr  `yaml:"when"`
	Grants grant.List `yaml:"grants"`
}

func (s *GrantRulesSettings) Validate() error {
	if len(s.Rules) == 0 {
		return fmt.Errorf("rules: at least one rule is required")
	}
	for i, r := range s.Rules {
		if r.When.Root == nil {
			return fmt.Errorf("rules[%d].when: an expression is required", i)
		}
		if err := validateAddedGrants(r.Grants); err != nil {
			return fmt.Errorf("rules[%d].%w", i, err)
		}
	}
	return nil
}

// validateAddedGrants checks the grants a hook or rule adds.
func validateAddedGrants(grants grant.List) error {
	if len(grants) == 0 {
		return fmt.Errorf("grants: at least one grant is required")
	}
	return nil
}

// UnmarshalYAML decodes `use` first, then decodes `settings` strictly into
// the struct registered for that hook. It follows AuthHook.UnmarshalYAML.
func (h *GrantHook) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a grant hook must be a mapping with a `use` key", node.Line)
	}

	var use GrantHookName
	var settingsNode, grantsNode *yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "use":
			if err := value.Decode(&use); err != nil {
				return err
			}
		case "settings":
			settingsNode = value
		case "grants":
			grantsNode = value
		default:
			return fmt.Errorf("line %d: unknown grant hook key %q, expected `use`, `settings` or `grants`", key.Line, key.Value)
		}
	}

	if use == "" {
		return fmt.Errorf("line %d: grant hook is missing `use`", node.Line)
	}
	newSettings, known := grantHookSettings[use]
	if !known {
		return fmt.Errorf("line %d: unknown grant hook %q, valid hooks are: %s", node.Line, use, joinGrantHookNames(grantHookSettings))
	}
	if settingsNode == nil || (settingsNode.Kind == yaml.ScalarNode && settingsNode.Tag == "!!null") {
		return fmt.Errorf("line %d: grant hook %q needs settings", node.Line, use)
	}
	settings := newSettings()
	if err := decodeStrict(settingsNode, settings); err != nil {
		return fmt.Errorf("line %d: invalid settings for grant hook %q: %w", settingsNode.Line, use, err)
	}
	var grants grant.List
	if grantsNode != nil && !(grantsNode.Kind == yaml.ScalarNode && grantsNode.Tag == "!!null") {
		if err := grantsNode.Decode(&grants); err != nil {
			return err
		}
	}
	h.Use, h.Settings, h.Grants = use, settings, grants
	return nil
}

// validateGrantHooks checks the top-level grants list.
func validateGrantHooks(c Config) error {
	for i, h := range c.Grants {
		if _, known := grantHookSettings[h.Use]; !known {
			return fmt.Errorf("grants[%d]: unknown hook %q (valid: %s)", i, h.Use, joinGrantHookNames(grantHookSettings))
		}
		if h.Settings == nil {
			return fmt.Errorf("grants[%d] (%s): settings are required", i, h.Use)
		}
		if err := h.Settings.Validate(); err != nil {
			return fmt.Errorf("grants[%d] (%s): settings.%w", i, h.Use, err)
		}
		if h.Use == GrantHookRules {
			if len(h.Grants) > 0 {
				return fmt.Errorf("grants[%d] (rules): grants: leave empty; each rule lists its own grants", i)
			}
			continue
		}
		if err := validateAddedGrants(h.Grants); err != nil {
			return fmt.Errorf("grants[%d] (%s): %w", i, h.Use, err)
		}
	}
	return nil
}

// redactedGrantHooks returns a copy of hooks with header values replaced by
// RedactedPlaceholder, in header hooks and in rules expressions. A value may
// be a secret a trusted proxy sets, and no key name says so.
func redactedGrantHooks(hooks []GrantHook) []GrantHook {
	if len(hooks) == 0 {
		return hooks
	}
	out := make([]GrantHook, len(hooks))
	for i, h := range hooks {
		out[i] = h
		switch s := h.Settings.(type) {
		case *GrantHeaderSettings:
			r := *s
			r.Values = make([]string, len(s.Values))
			for j := range r.Values {
				r.Values[j] = RedactedPlaceholder
			}
			out[i].Settings = &r
		case *GrantRulesSettings:
			r := GrantRulesSettings{Rules: make([]GrantRule, len(s.Rules))}
			for j, rule := range s.Rules {
				r.Rules[j] = rule
				if rule.When.Root != nil {
					r.Rules[j].When.Source = rule.When.Root.render(true)
				}
			}
			out[i].Settings = &r
		}
	}
	return out
}
