package socketauthority

import (
	"net/netip"
	"slices"
)

// AddressPlan separates addresses eligible for public discovery from a
// host-only candidate that can serve a LAN even if no primary binds.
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
func (p AddressPlan) sameRequest(other AddressPlan) bool {
	return slices.Equal(p.Primary, other.Primary) && (len(p.Primary) > 0 || p.HostOnly == other.HostOnly)
}

// Admission budgets the full primary set. A host-only LAN needs one slot.
func (p AddressPlan) admissionCost() int { return max(1, len(p.Primary)) }

func (p AddressPlan) bindings() []addressBinding {
	bindings := make([]addressBinding, 0, len(p.Primary)+1)
	for _, ip := range p.Primary {
		bindings = append(bindings, addressBinding{source: ip})
	}
	if p.HostOnly.IsValid() {
		bindings = append(bindings, addressBinding{source: p.HostOnly, hostOnly: true})
	}
	return bindings
}
