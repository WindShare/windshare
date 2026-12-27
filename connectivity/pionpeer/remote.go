package pionpeer

import (
	"net"
	"net/netip"
	"sync"
)

// Pion passes resolved addresses to the filter before pairing, but omits
// candidate IDs. A single address in the selected family is conclusive.
// Multiple ports on that address are fine. Never guess between different IPs.
type remoteCandidates struct {
	mu     sync.Mutex
	v4, v6 candidateAddress
}

type candidateAddress struct {
	first     netip.Addr
	ambiguous bool
}

func (r *remoteCandidates) family(ip netip.Addr) *candidateAddress {
	if ip.Is4() {
		return &r.v4
	}
	return &r.v6
}

func (r *remoteCandidates) observe(raw net.IP) bool {
	if ip, ok := netip.AddrFromSlice(raw); ok {
		ip = ip.Unmap()
		r.mu.Lock()
		family := r.family(ip)
		if !family.first.IsValid() {
			family.first = ip
		} else if family.first != ip {
			family.ambiguous = true
		}
		r.mu.Unlock()
	}
	return true
}

func (r *remoteCandidates) unique(local netip.Addr) netip.Addr {
	r.mu.Lock()
	defer r.mu.Unlock()
	family := r.family(local)
	if family.ambiguous {
		return netip.Addr{}
	}
	return family.first
}

// DestinationIP is a snapshot at selection. Later trickle candidates cannot
// change the route evidence of an already selected pair.
func (p PairFacts) DestinationIP() netip.Addr {
	if p.RemotePort == 0 {
		return netip.Addr{}
	}
	if p.resolvedRemote.IsValid() {
		return p.resolvedRemote
	}
	ip, _ := netip.ParseAddr(p.RemoteAddress)
	return ip.Unmap()
}
