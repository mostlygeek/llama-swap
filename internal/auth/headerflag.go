package auth

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/auth/grant"
)

// HeaderFlagPrefix starts the name of every header flag.
const HeaderFlagPrefix = "x-llama-swap-"

// Header flags a request can send as HeaderFlagPrefix + name, when it holds
// grant.AllowHeaderFlag for the name.
const (
	// FlagNoCapture set to true keeps the request out of the capture store.
	FlagNoCapture = "no-capture"
)

// HeaderFlag returns the value of r's x-llama-swap-<name> header when r sent
// it and holds the allowHeaderFlag grant for name. Without the grant the
// header is ignored.
func HeaderFlag(r *http.Request, name string) (string, bool) {
	v := r.Header.Get(HeaderFlagPrefix + name)
	if v == "" || !Has(r, grant.AllowHeaderFlag(name)) {
		return "", false
	}
	return v, true
}

// HeaderFlagTrue reports whether r sent header flag name as a true boolean
// (1, t, true, ...) and holds the grant for it.
func HeaderFlagTrue(r *http.Request, name string) bool {
	v, ok := HeaderFlag(r, name)
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(v)
	return err == nil && b
}

// notHeaderFlags are x-llama-swap- headers that are not flags: they change
// nothing about how a request is handled and need no grant.
var notHeaderFlags = map[string]bool{"ui": true}

// StripUngrantedHeaderFlags removes every x-llama-swap-<flag> header r sent
// without the allowHeaderFlag grant for it, flags llama-swap doesn't know
// included. Requests are forwarded to peers and upstreams with their
// headers, and a peer may trust the key it was sent with more than this
// server trusted the client. Granted flags stay.
func StripUngrantedHeaderFlags(r *http.Request) {
	for key := range r.Header {
		lower := strings.ToLower(key)
		name, ok := strings.CutPrefix(lower, HeaderFlagPrefix)
		if !ok || notHeaderFlags[name] || Has(r, grant.AllowHeaderFlag(name)) {
			continue
		}
		delete(r.Header, key)
	}
}
