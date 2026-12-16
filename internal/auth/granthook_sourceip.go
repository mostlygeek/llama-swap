package auth

import (
	"net"
	"net/http"
	"net/netip"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// sourceIPMatcher matches the direct peer's address. X-Forwarded-For is
// ignored: any client can send it.
type sourceIPMatcher []netip.Prefix

func newSourceIPMatcher(c *config.GrantSourceIPSettings) sourceIPMatcher {
	return sourceIPMatcher(c.Prefixes())
}

func (m sourceIPMatcher) match(r *http.Request, _ *Identity) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.WithZone("").Unmap()
	for _, p := range m {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
