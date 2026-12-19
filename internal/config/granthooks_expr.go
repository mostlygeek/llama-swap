package config

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// GrantOp is the kind of a GrantNode.
type GrantOp int

const (
	GrantCond GrantOp = iota // a condition, in Cond
	GrantAnd                 // every one of Kids
	GrantOr                  // any one of Kids
)

// GrantNode is one node of a parsed rules expression.
type GrantNode struct {
	Op   GrantOp
	Kids []*GrantNode
	Cond GrantSettings
}

// GrantExpr is a grant rule's `when`: conditions written as function calls,
// combined with & (and), | (or) and parentheses, & binding tighter:
//
//	sourceIP(192.168.1.0/24, fd00::/8) & (keyName(ci-*) | header(X-Team, research))
//
// Arguments are bare text up to the next ',' or ')', trimmed, or quoted with
// "..." (\" and \\ escape) when they hold ',', ')', '(' or '"'. There is no
// negation: a condition that can't tell is false, so "not" would match
// requests it knows nothing about.
type GrantExpr struct {
	Source string
	Root   *GrantNode
}

func (e *GrantExpr) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return fmt.Errorf("line %d: when must be a string expression", node.Line)
	}
	root, err := ParseGrantExpr(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: when: %w", node.Line, err)
	}
	e.Source, e.Root = node.Value, root
	return nil
}

func (e GrantExpr) MarshalYAML() (any, error) { return e.Source, nil }

// ParseGrantExpr parses and validates a rules expression. Errors give the
// 1-based column they are about.
func ParseGrantExpr(src string) (*GrantNode, error) {
	p := &grantParser{src: src}
	p.skipSpace()
	if p.pos == len(src) {
		return nil, fmt.Errorf("expression is empty")
	}
	n, err := p.or()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(src) {
		return nil, p.errorf("unexpected %q, expected & or |", src[p.pos])
	}
	return n, nil
}

type grantParser struct {
	src string
	pos int
}

func (p *grantParser) errorf(format string, args ...any) error {
	return fmt.Errorf("col %d: %s", p.pos+1, fmt.Sprintf(format, args...))
}

func (p *grantParser) skipSpace() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\n') {
		p.pos++
	}
}

func (p *grantParser) peek() byte {
	p.skipSpace()
	if p.pos == len(p.src) {
		return 0
	}
	return p.src[p.pos]
}

func (p *grantParser) or() (*GrantNode, error) {
	return p.binary('|', GrantOr, p.and)
}

func (p *grantParser) and() (*GrantNode, error) {
	return p.binary('&', GrantAnd, p.factor)
}

func (p *grantParser) binary(op byte, kind GrantOp, next func() (*GrantNode, error)) (*GrantNode, error) {
	first, err := next()
	if err != nil {
		return nil, err
	}
	kids := []*GrantNode{first}
	for p.peek() == op {
		p.pos++
		n, err := next()
		if err != nil {
			return nil, err
		}
		kids = append(kids, n)
	}
	if len(kids) == 1 {
		return first, nil
	}
	return &GrantNode{Op: kind, Kids: kids}, nil
}

func (p *grantParser) factor() (*GrantNode, error) {
	switch c := p.peek(); {
	case c == 0:
		return nil, p.errorf("expression ends early, expected a condition")
	case c == '(':
		p.pos++
		n, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.peek() != ')' {
			return nil, p.errorf("expected )")
		}
		p.pos++
		return n, nil
	default:
		return p.call()
	}
}

func isIdentByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func (p *grantParser) call() (*GrantNode, error) {
	start := p.pos
	for p.pos < len(p.src) && isIdentByte(p.src[p.pos]) {
		p.pos++
	}
	name := GrantHookName(p.src[start:p.pos])
	if name == "" {
		return nil, p.errorf("unexpected %q, expected a condition like sourceIP(...)", p.src[p.pos])
	}
	build, ok := grantConditions[name]
	if !ok {
		p.pos = start
		return nil, p.errorf("unknown condition %q, valid conditions are: %s", name, joinGrantHookNames(grantConditions))
	}
	if p.peek() != '(' {
		return nil, p.errorf("expected ( after %s", name)
	}
	p.pos++
	args, err := p.args()
	if err != nil {
		return nil, err
	}
	end := p.pos
	p.pos = start
	if len(args) == 0 {
		return nil, p.errorf("%s needs at least one argument", name)
	}
	cond := build(args)
	if err := cond.Validate(); err != nil {
		return nil, p.errorf("%s: %v", name, err)
	}
	p.pos = end
	return &GrantNode{Op: GrantCond, Cond: cond}, nil
}

// args reads arguments up to and including the closing ')'.
func (p *grantParser) args() ([]string, error) {
	var args []string
	if p.peek() == ')' {
		p.pos++
		return nil, nil
	}
	for {
		arg, err := p.arg()
		if err != nil {
			return nil, err
		}
		args = append(args, arg)
		switch p.peek() {
		case ',':
			p.pos++
		case ')':
			p.pos++
			return args, nil
		default:
			return nil, p.errorf("expected , or ) after an argument")
		}
	}
}

func (p *grantParser) arg() (string, error) {
	if p.peek() == '"' {
		p.pos++
		var sb strings.Builder
		for p.pos < len(p.src) {
			c := p.src[p.pos]
			switch c {
			case '"':
				p.pos++
				return sb.String(), nil
			case '\\':
				if p.pos+1 < len(p.src) && (p.src[p.pos+1] == '"' || p.src[p.pos+1] == '\\') {
					sb.WriteByte(p.src[p.pos+1])
					p.pos += 2
					continue
				}
			}
			sb.WriteByte(c)
			p.pos++
		}
		return "", p.errorf("unterminated quoted argument")
	}
	start := p.pos
	for p.pos < len(p.src) && !strings.ContainsRune(",()\"", rune(p.src[p.pos])) {
		p.pos++
	}
	arg := strings.TrimSpace(p.src[start:p.pos])
	if arg == "" {
		return "", p.errorf("empty argument")
	}
	return arg, nil
}

// render writes n back as an expression. With redact, header values are
// replaced by RedactedPlaceholder: they may be secrets a proxy sets.
func (n *GrantNode) render(redact bool) string {
	switch n.Op {
	case GrantAnd, GrantOr:
		sep := " & "
		if n.Op == GrantOr {
			sep = " | "
		}
		parts := make([]string, len(n.Kids))
		for i, k := range n.Kids {
			parts[i] = k.render(redact)
			if n.Op == GrantAnd && k.Op == GrantOr {
				parts[i] = "(" + parts[i] + ")"
			}
		}
		return strings.Join(parts, sep)
	}
	var name GrantHookName
	var args []string
	switch c := n.Cond.(type) {
	case *GrantSourceIPSettings:
		name, args = GrantHookSourceIP, c.CIDRs
	case *GrantKeyNameSettings:
		name, args = GrantHookKeyName, c.Names
	case *GrantTailcatNodeSettings:
		name, args = GrantHookTailcat, c.Nodes
	case *GrantHeaderSettings:
		name, args = GrantHookHeader, append([]string{c.Name}, c.Values...)
		if redact {
			args = []string{c.Name}
			for range c.Values {
				args = append(args, RedactedPlaceholder)
			}
		}
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = quoteGrantArg(a)
	}
	return string(name) + "(" + strings.Join(quoted, ", ") + ")"
}

func quoteGrantArg(a string) string {
	if !strings.ContainsAny(a, ",()\"") && strings.TrimSpace(a) == a {
		return a
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(a) + `"`
}
