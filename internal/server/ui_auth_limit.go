package server

import (
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	uiSignInPeerLimit = 4096
	uiSignInIdleTime  = time.Minute
)

type uiSignInPeer struct {
	*rate.Limiter
	lastSeen time.Time
}

type uiSignInLimits struct {
	mu          sync.Mutex
	peers       map[netip.Addr]uiSignInPeer
	nextCleanup time.Time
	overflow    *rate.Limiter
}

func newUISignInLimits() *uiSignInLimits {
	return &uiSignInLimits{
		peers:    make(map[netip.Addr]uiSignInPeer),
		overflow: rate.NewLimiter(2, 10),
	}
}

func (limits *uiSignInLimits) allow(remoteAddr string, now time.Time) bool {
	// Use the direct connection address. Forwarded headers are untrusted.
	peer, _ := netip.ParseAddrPort(remoteAddr)
	addr := peer.Addr().Unmap().WithZone("")
	if addr.Is6() {
		// IPv6 privacy addresses on the same subnet share an allowance.
		addr = netip.PrefixFrom(addr, 64).Masked().Addr()
	}

	limits.mu.Lock()
	defer limits.mu.Unlock()

	entry, ok := limits.peers[addr]
	if !ok {
		if len(limits.peers) == uiSignInPeerLimit && !now.Before(limits.nextCleanup) {
			for addr, entry := range limits.peers {
				if now.Sub(entry.lastSeen) >= uiSignInIdleTime {
					delete(limits.peers, addr)
				}
			}
			limits.nextCleanup = now.Add(uiSignInIdleTime)
		}
		if len(limits.peers) == uiSignInPeerLimit {
			// Preserve active allowances when the bounded table is full.
			return limits.overflow.AllowN(now, 1)
		}
		entry.Limiter = rate.NewLimiter(2, 10)
	}

	entry.lastSeen = now
	limits.peers[addr] = entry
	return entry.AllowN(now, 1)
}
