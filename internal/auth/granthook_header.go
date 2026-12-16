package auth

import (
	"net/http"
	"slices"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// headerMatcher matches a request header the client sent, by presence or by
// exact value.
type headerMatcher struct {
	name   string
	values []string
}

func newHeaderMatcher(c *config.GrantHeaderSettings) headerMatcher {
	return headerMatcher{name: http.CanonicalHeaderKey(c.Name), values: c.Values}
}

func (m headerMatcher) match(r *http.Request, _ *Identity) bool {
	got := r.Header.Values(m.name)
	if m.name == "Host" && r.Host != "" {
		// net/http moves Host out of Header into r.Host.
		got = []string{r.Host}
	}
	if len(got) == 0 {
		return false
	}
	if len(m.values) == 0 {
		return true
	}
	for _, v := range got {
		if slices.Contains(m.values, v) {
			return true
		}
	}
	return false
}
