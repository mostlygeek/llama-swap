package auth

import (
	"fmt"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/config"
)

// GrantHook is one built entry of the top-level grants list. It runs on a
// request the auth chain allowed, after the allowing hook filled in id and
// before id is sealed, and returns the grants to add for what is true of the
// request. Grant hooks only add grants; they never decide whether a request
// gets in.
type GrantHook interface {
	// Name identifies the hook in logs, e.g. "grants[0]:sourceIP".
	Name() string
	// Grants returns the grants to add, or nil when nothing matched. The bag
	// is shared by every request and must not be changed. An error means the
	// hook could not decide; the request fails with a 500.
	Grants(r *http.Request, id *Identity) (*grant.Bag, error)
}

// matcher is one condition. A condition that can't tell, such as keyName on
// a request whose hook named no subject, is false.
type matcher interface {
	match(r *http.Request, id *Identity) bool
}

type grantRule struct {
	when   matcher
	grants *grant.Bag
}

// grantHook runs its rules and adds the grants of every one that matches.
// Single-condition hooks have one rule.
type grantHook struct {
	name  string
	rules []grantRule
}

func (h *grantHook) Name() string { return h.name }

func (h *grantHook) Grants(r *http.Request, id *Identity) (*grant.Bag, error) {
	var matched []*grant.Bag
	for _, rule := range h.rules {
		if rule.when.match(r, id) {
			matched = append(matched, rule.grants)
		}
	}
	switch len(matched) {
	case 0:
		return nil, nil
	case 1:
		return matched[0], nil
	}
	out := &grant.Bag{}
	for _, b := range matched {
		out.Merge(b)
	}
	return out, nil
}

// NewGrantHooks builds the grants list from a validated config.
func NewGrantHooks(hooks []config.GrantHook) ([]GrantHook, error) {
	out := make([]GrantHook, 0, len(hooks))
	for i, h := range hooks {
		rules, err := grantRules(h)
		if err != nil {
			return nil, fmt.Errorf("grants[%d] (%s): %w", i, h.Use, err)
		}
		out = append(out, &grantHook{name: fmt.Sprintf("grants[%d]:%s", i, h.Use), rules: rules})
	}
	return out, nil
}

func grantRules(h config.GrantHook) ([]grantRule, error) {
	rs, ok := h.Settings.(*config.GrantRulesSettings)
	if !ok {
		m, err := newMatcher(h.Settings)
		if err != nil {
			return nil, err
		}
		return []grantRule{{when: m, grants: bagOf(h.Grants)}}, nil
	}
	rules := make([]grantRule, 0, len(rs.Rules))
	for i, r := range rs.Rules {
		m, err := newExprMatcher(r.When.Root)
		if err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", i, err)
		}
		rules = append(rules, grantRule{when: m, grants: bagOf(r.Grants)})
	}
	return rules, nil
}

func bagOf(grants grant.List) *grant.Bag {
	b := &grant.Bag{}
	for _, g := range grants {
		b.Set(g)
	}
	return b
}

func newMatcher(s config.GrantSettings) (matcher, error) {
	switch s := s.(type) {
	case *config.GrantSourceIPSettings:
		return newSourceIPMatcher(s), nil
	case *config.GrantKeyNameSettings:
		return keyNameMatcher(s.Names), nil
	case *config.GrantHeaderSettings:
		return newHeaderMatcher(s), nil
	case *config.GrantTailcatNodeSettings:
		return tailcatNodeMatcher(s.Nodes), nil
	default:
		return nil, fmt.Errorf("no matcher for settings %T", s)
	}
}

type allOf []matcher

func (a allOf) match(r *http.Request, id *Identity) bool {
	for _, m := range a {
		if !m.match(r, id) {
			return false
		}
	}
	return true
}

type anyOf []matcher

func (a anyOf) match(r *http.Request, id *Identity) bool {
	for _, m := range a {
		if m.match(r, id) {
			return true
		}
	}
	return false
}

func newExprMatcher(n *config.GrantNode) (matcher, error) {
	if n == nil {
		return nil, fmt.Errorf("empty expression")
	}
	if n.Op == config.GrantCond {
		return newMatcher(n.Cond)
	}
	kids := make([]matcher, 0, len(n.Kids))
	for _, k := range n.Kids {
		m, err := newExprMatcher(k)
		if err != nil {
			return nil, err
		}
		kids = append(kids, m)
	}
	if n.Op == config.GrantAnd {
		return allOf(kids), nil
	}
	return anyOf(kids), nil
}
