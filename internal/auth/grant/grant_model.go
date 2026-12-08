package grant

import (
	"errors"
	"regexp"
	"strings"
)

// Model allows using the local or peer models a pattern matches, by the
// fully qualified model ID the request is routed to: aliases resolved,
// selectors and profiles applied. The server checks it in one place, right
// before routing. In a pattern, * matches within one /-separated segment and
// ** across segments; everything else is literal. Model("**") matches every
// model.
var Model = newKind("model", parseModelPattern, compileModelPattern,
	func(have modelPattern, want string) bool { return have.match(want) })

func parseModelPattern(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("model pattern cannot be empty")
	}
	return p, nil
}

type modelPattern struct {
	exact string         // a pattern without '*'
	re    *regexp.Regexp // otherwise
}

func compileModelPattern(p string) modelPattern {
	if !strings.Contains(p, "*") {
		return modelPattern{exact: p}
	}
	var sb strings.Builder
	sb.WriteString(`(?s)^`)
	for i := 0; i < len(p); {
		switch {
		case strings.HasPrefix(p[i:], "**"):
			sb.WriteString(`.*`)
			i += 2
		case p[i] == '*':
			sb.WriteString(`[^/]*`)
			i++
		default:
			j := strings.IndexByte(p[i:], '*')
			if j < 0 {
				j = len(p) - i
			}
			sb.WriteString(regexp.QuoteMeta(p[i : i+j]))
			i += j
		}
	}
	sb.WriteString(`$`)
	// Can't fail: the only syntax not escaped by QuoteMeta is written above.
	return modelPattern{re: regexp.MustCompile(sb.String())}
}

func (p modelPattern) match(id string) bool {
	if p.re == nil {
		return id != "" && id == p.exact
	}
	return p.re.MatchString(id)
}
