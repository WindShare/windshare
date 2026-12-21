package socketauthority

import (
	"net/netip"
	"slices"
)

// AddressPlan separates the admitted path from a single opportunistic
// host candidate. Keeping the plan separate from the bound endpoints lets
// retries reuse their lease even after a failed or capacity-limited bind.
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
	count := len(plan.Primary)
	if ip := p.HostOnly; ip.IsValid() && !seen[ip] {
		if ip.IsUnspecified() || ip.IsMulticast() {
			return AddressPlan{}, ErrInvalid
		}
		plan.HostOnly = ip
		count++
	}
	if count == 0 || count > MaxAddressesPerPath {
		return AddressPlan{}, ErrInvalid
	}
	return plan, nil
}

func (p AddressPlan) equal(other AddressPlan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary)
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
