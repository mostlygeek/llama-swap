package auth

import (
	"github.com/mostlygeek/llama-swap/internal/auth/grant"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// Credential says how the credential a hook accepted reached llama-swap.
type Credential int

const (
	CredentialNone   Credential = iota
	CredentialBasic             // Authorization: Basic, password field
	CredentialBearer            // Authorization: Bearer
	CredentialHeader            // x-api-key
)

func (c Credential) String() string {
	switch c {
	case CredentialBasic:
		return "basic"
	case CredentialBearer:
		return "bearer"
	case CredentialHeader:
		return "x-api-key"
	default:
		return "none"
	}
}

func credentialFrom(src swaputil.KeySource) Credential {
	switch src {
	case swaputil.KeySourceBasic:
		return CredentialBasic
	case swaputil.KeySourceBearer:
		return CredentialBearer
	case swaputil.KeySourceHeader:
		return CredentialHeader
	default:
		return CredentialNone
	}
}

// Identity is what one hook learned about a request. Each hook gets a fresh
// one, and only the one from the hook that allows the request is kept. It
// never holds key material.
type Identity struct {
	credential Credential
	subject    string
	tailcat    string
	grants     grant.Bag
	sealed     bool
}

// Credential reports how the accepted credential arrived; CredentialNone when
// the request was allowed without one.
func (i *Identity) Credential() Credential { return i.credential }

// SetCredential panics once the Identity is sealed (see NewContext).
func (i *Identity) SetCredential(c Credential) {
	if i.sealed {
		panic("auth: SetCredential on a sealed Identity")
	}
	i.credential = c
}

// Subject names who the accepted credential belongs to, such as a key's name
// in an authFile; empty when the hook doesn't know.
func (i *Identity) Subject() string { return i.subject }

// SetSubject panics once the Identity is sealed (see NewContext). The subject
// is shown in logs, so it must never be key material.
func (i *Identity) SetSubject(s string) {
	if i.sealed {
		panic("auth: SetSubject on a sealed Identity")
	}
	i.subject = s
}

// TailcatNode is the client node key, in "nodekey:..." form, that Tailcat
// authenticated for the connection the request came in on; empty for requests
// that didn't arrive over the Tailcat listener. The auth middleware sets it
// whichever hook allows the request, since Tailcat is only the transport.
func (i *Identity) TailcatNode() string { return i.tailcat }

// SetTailcatNode panics once the Identity is sealed (see NewContext).
func (i *Identity) SetTailcatNode(nodeKey string) {
	if i.sealed {
		panic("auth: SetTailcatNode on a sealed Identity")
	}
	i.tailcat = nodeKey
}

// Grants is what the request may do. A hook sets grants on it before
// returning Allow; the middleware hands it to handlers.
func (i *Identity) Grants() *grant.Bag { return &i.grants }
