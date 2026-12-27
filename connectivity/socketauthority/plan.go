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

// Frozen plans contain unique IPs. A permutation has the same admission
// cost and can reuse the original ports in their original order. With no
// primary, the LAN address itself is the mandatory binding.
func (p AddressPlan) sameBindings(other AddressPlan) bool {
	if len(p.Primary) != len(other.Primary) {
		return false
	}
	if len(p.Primary) == 0 {
		return p.HostOnly == other.HostOnly
	}
	if slices.Equal(p.Primary, other.Primary) {
		return true
	}
	for _, ip := range p.Primary {
		if !slices.Contains(other.Primary, ip) {
			return false
		}
	}
	return true
}

// Most activations can reuse the frozen order without another copy.
// Reordered candidates must pass the same deduplication as the original
// request before comparing their mandatory bindings.
func (p AddressPlan) atActivation(current AddressPlan) (AddressPlan, error) {
	if len(p.Primary) > 0 && slices.Equal(p.Primary, current.Primary) {
		return p.withHostOnly(current.HostOnly)
	}
	plan, err := current.freeze()
	if err != nil || !p.sameBindings(plan) {
		return AddressPlan{}, ErrInvalid
	}
	return plan, nil
}

// Admission budgets the full primary set. A host-only LAN needs one slot.
func (p AddressPlan) admissionCost() int { return max(1, len(p.Primary)) }

func (p AddressPlan) primaryBindings() []addressBinding {
	bindings := make([]addressBinding, 0, len(p.Primary)+1)
	for _, ip := range p.Primary {
		bindings = append(bindings, addressBinding{source: ip})
	}
	return bindings
}
