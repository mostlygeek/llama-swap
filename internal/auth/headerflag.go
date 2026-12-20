package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// HeaderFlagPrefix starts the name of every header flag.
const HeaderFlagPrefix = "x-llama-swap-"

// Header flags a request can send as HeaderFlagPrefix + name, when it holds
// grant.AllowHeaderFlag for the name.
const (
	// FlagNoCapture set to true keeps the request out of the capture store.
	FlagNoCapture     = "no-capture"
	FlagGPU           = "gpu"
	FlagContextTokens = "context-tokens"
)

type refusedHeaderFlagsKey struct{}

type refusedHeaderFlags struct{ names map[string]struct{} }

// HeaderFlagRefused reports whether auth middleware stripped this ungranted
// flag. Placement uses it to reject the request instead of silently routing it.
func HeaderFlagRefused(r *http.Request, name string) bool {
	refused, _ := r.Context().Value(refusedHeaderFlagsKey{}).(*refusedHeaderFlags)
	if refused == nil {
		return false
	}
	_, ok := refused.names[strings.ToLower(name)]
	return ok
}

// HeaderFlag returns the value of r's x-llama-swap-<name> header when r sent
// it and holds the allowHeaderFlag grant for name. Without the grant the
// header is ignored.
func HeaderFlag(r *http.Request, name string) (string, bool) {
	v := r.Header.Get(HeaderFlagPrefix + name)
	if v == "" || !canSendHeaderFlag(r, name) {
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
	var refused *refusedHeaderFlags
	for key := range r.Header {
		lower := strings.ToLower(key)
		name, ok := strings.CutPrefix(lower, HeaderFlagPrefix)
		if !ok || notHeaderFlags[name] || canSendHeaderFlag(r, name) {
			continue
		}
		values := r.Header.Values(key)
		if name != FlagContextTokens || len(values) != 1 || values[0] != "" {
			if refused == nil {
				refused, _ = r.Context().Value(refusedHeaderFlagsKey{}).(*refusedHeaderFlags)
				if refused == nil {
					refused = &refusedHeaderFlags{names: make(map[string]struct{})}
					*r = *r.WithContext(context.WithValue(r.Context(), refusedHeaderFlagsKey{}, refused))
				}
			}
			refused.names[name] = struct{}{}
		}
		delete(r.Header, key)
	}
}
