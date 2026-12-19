package router

import (
	"fmt"
	"net/http"
	"strconv"

	"github.com/mostlygeek/llama-swap/internal/auth"
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

const contextTokensHeader = "X-Llama-Swap-Context-Tokens"

// placementContextRequest consumes the per-request context override and
// returns the requested token count, or 0 when the request asks for none.
// Only a credentialed identity with the root grant may change a model's
// context: the allow hook grants root without a credential, so it is rejected.
func placementContextRequest(r *http.Request, maxTokens int) (int, error) {
	values := r.Header.Values(contextTokensHeader)
	r.Header.Del(contextTokensHeader)
	if len(values) == 0 {
		return 0, nil
	}
	if len(values) > 1 {
		return 0, fmt.Errorf("context token override must be sent once")
	}
	value := values[0]
	if value == "" {
		return 0, nil
	}

	if maxTokens <= 0 {
		return 0, fmt.Errorf("context token override is not enabled")
	}
	id := auth.FromRequest(r)
	if id == nil || id.Credential() == auth.CredentialNone {
		return 0, fmt.Errorf("context token override requires an authenticated credential")
	}
	if !auth.Has(r, grant.Root) {
		return 0, fmt.Errorf("context token override requires the root grant")
	}

	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, fmt.Errorf("context token override must be a single decimal number")
		}
	}
	tokens, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("context token override is out of range")
	}
	if tokens <= 0 {
		return 0, fmt.Errorf("context token override must be positive")
	}
	if tokens > maxTokens {
		return 0, fmt.Errorf("context token override exceeds the maximum of %d", maxTokens)
	}
	return tokens, nil
}
