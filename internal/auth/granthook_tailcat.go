package auth

import (
	"net/http"
	"slices"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// tailcatNodeMatcher matches the Tailcat client node key on the Identity. A
// request that didn't come over Tailcat never matches, even with "*".
type tailcatNodeMatcher []string

func (m tailcatNodeMatcher) match(_ *http.Request, id *Identity) bool {
	node := id.TailcatNode()
	if node == "" {
		return false
	}
	return slices.Contains(m, config.TailcatAllowAll) || slices.Contains(m, node)
}
