package socketauthority

import (
	"net/netip"
	"slices"
)

// AddressPlan separates primary sockets from a single host-only candidate.
// With no primary, that candidate is the required socket for a host-only LAN.
type AddressPlan struct {
	Primary  []netip.Addr
	HostOnly netip.Addr
}

func (p AddressPlan) freeze() (AddressPlan, error) {
	seen := make(map[netip.Addr]bool)
	plan := AddressPlan{Primary: make([]netip.Addr, 0, min(len(p.Primary), MaxAddressesPerPath))}
	for _, ip := range p.Primary {
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
			return AddressPlan{}, ErrInvalid
		}
		if !seen[ip] {
			plan.Primary = append(plan.Primary, ip)
			seen[ip] = true
		}
	}
	return plan.withHostOnly(p.HostOnly)
}

func (p AddressPlan) withHostOnly(ip netip.Addr) (AddressPlan, error) {
	if slices.Contains(p.Primary, ip) {
		ip = netip.Addr{}
	}
	count := len(p.Primary)
	if ip.IsValid() {
		if ip.IsUnspecified() || ip.IsMulticast() {
			return AddressPlan{}, ErrInvalid
		}
		count++
	}
	if count == 0 || count > MaxAddressesPerPath {
		return AddressPlan{}, ErrInvalid
	}
	p.HostOnly = ip
	return p, nil
}

// Standby preference guides fresh binds. It cannot change an existing
// allocation whose endpoints have already been validated by the network owner.
func (p AddressPlan) sameRequired(other AddressPlan) bool {
	return slices.Equal(p.Primary, other.Primary) && (len(p.Primary) > 0 || p.HostOnly == other.HostOnly)
}

// A host-only LAN still needs one socket when it is the only option.
func (p AddressPlan) required() int { return max(1, len(p.Primary)) }

func (p AddressPlan) within(capacity int) []netip.Addr {
	n := len(p.Primary)
	if p.HostOnly.IsValid() && capacity > n {
		return append(p.Primary[:n:n], p.HostOnly)
	}
	return p.Primary
}
