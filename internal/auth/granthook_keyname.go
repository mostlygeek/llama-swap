package auth

import (
	"net/http"
	"path"
)

// keyNameMatcher matches the subject the allowing auth hook set, such as an
// authFile key's name. A request whose hook set none never matches.
type keyNameMatcher []string

func (m keyNameMatcher) match(_ *http.Request, id *Identity) bool {
	subject := id.Subject()
	if subject == "" {
		return false
	}
	for _, p := range m {
		if ok, _ := path.Match(p, subject); ok {
			return true
		}
	}
	return false
}
