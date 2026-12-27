package hostaddress

import (
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/networkstate"
)

// Plan keeps the preferred candidates for new allocations separate from
// the network evidence needed to validate already bound sockets.
type Plan struct {
	Selection
	required networkstate.State
	standbys map[netip.Addr][]networkstate.Address
}

func PlanFor(snapshot networkstate.Snapshot) Plan {
	facts := snapshot.State()
	selection, routes := selectCandidates(facts.Addresses, facts.Routes)
	plan := Plan{Selection: selection}
	facts.Addresses = slices.DeleteFunc(facts.Addresses, func(a networkstate.Address) bool {
		c := Candidate{IP: a.IP, InterfaceIndex: a.InterfaceIndex}
		// Non-ICE addresses such as link-local IPv6 can supply gateway discovery.
		if !routes.hostOnly(c) {
			return false
		}
		if len(selection.Primary) == 0 {
			// A host-only LAN has no primary socket to fall back to.
			return c != selection.HostOnly
		}
		// A better-ranked address can appear while an older one is bound.
		// Preserve adapter identity even when sockets collapse duplicate IPs.
		if plan.standbys == nil {
			plan.standbys = make(map[netip.Addr][]networkstate.Address)
		}
		plan.standbys[a.IP] = append(plan.standbys[a.IP], a)
		return true
	})
	plan.required = facts
	return plan
}

func (p Plan) sameStandby(other Plan, ip netip.Addr) bool {
	return slices.EqualFunc(p.standbys[ip], other.standbys[ip], networkstate.Address.Equivalent)
}

// Equivalent compares the choice and evidence for a fresh allocation.
func (p Plan) Equivalent(other Plan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary) &&
		p.required.SameNetwork(other.required) && p.sameStandby(other, p.HostOnly.IP)
}

// Ranking can change even when every binding is still valid. Compare the
// selected interfaces before collapsing duplicate IPs for socket admission.
func samePrimaryBindings(a, b []Candidate) bool {
	if len(a) != len(b) {
		return false
	}
	if slices.Equal(a, b) {
		return true
	}
	counts := make(map[Candidate]int, len(a))
	for _, candidate := range a {
		counts[candidate]++
	}
	for _, candidate := range b {
		if counts[candidate] == 0 {
			return false
		}
		counts[candidate]--
	}
	return true
}

// Preserves checks the dependencies of the live generation. A preferred
// standby that never bound cannot invalidate any of its sockets.
func (p Plan) Preserves(previous Plan, boundHostOnly []netip.Addr) bool {
	if !p.required.SameBindings(previous.required) || !samePrimaryBindings(p.Primary, previous.Primary) {
		return false
	}
	for _, ip := range boundHostOnly {
		if !p.sameStandby(previous, ip) {
			return false
		}
	}
	return true
}
