package auth

import (
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

// The grant checks this package makes. Each answers one question about a
// request and fails closed: anything it can't answer is false.

// canSendHeaderFlag reports whether r may send x-llama-swap-<name>.
func canSendHeaderFlag(r *http.Request, name string) bool {
	return Has(r, grant.AllowHeaderFlag(name))
}
