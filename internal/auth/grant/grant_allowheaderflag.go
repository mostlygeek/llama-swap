package grant

import (
	"errors"
	"path"
	"regexp"
)

// AllowHeaderFlag allows a request to change how llama-swap handles it with
// an x-llama-swap-<flag> header, for the flags a pattern matches. The value is
// the flag's short name, without the prefix: AllowHeaderFlag("no-capture")
// covers x-llama-swap-no-capture. In a pattern, * matches any run of
// characters. A request with the header but not the grant is handled as if
// it hadn't sent it.
var AllowHeaderFlag = newKind("allowHeaderFlag", parseHeaderFlagPattern,
	func(p string) string { return p },
	func(have, want string) bool {
		ok, _ := path.Match(have, want)
		return ok
	})

var headerFlagPattern = regexp.MustCompile(`^[a-z0-9*-]+$`)

func parseHeaderFlagPattern(p string) (string, error) {
	if !headerFlagPattern.MatchString(p) {
		return "", errors.New("header flag pattern may only use lowercase letters, digits, '-' and '*'")
	}
	return p, nil
}
