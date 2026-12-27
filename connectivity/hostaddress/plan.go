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

// Transition separates changes to the shared catalog and admission plan
// from the subset of old sources whose sockets can no longer be reused.
type Transition struct {
	SameGateways, SameAdmission, SameForwarding bool
	resumed                                     bool
	invalidPrimary                              map[netip.Addr]bool
	previous, next                              map[netip.Addr][]networkstate.Address
}

// Only a LAN with no primary must reserve its standby up front.
func (s Selection) SameAdmission(other Selection) bool {
	return samePrimaryBindings(s.Primary, other.Primary) && (len(s.Primary) > 0 || s.HostOnly == other.HostOnly)
}

func (p Plan) TransitionFrom(previous Plan) Transition {
	t := Transition{
		previous: previous.standbys, next: p.standbys,
		SameGateways:   p.required.SameGatewayInputs(previous.required),
		SameAdmission:  p.SameAdmission(previous.Selection),
		SameForwarding: p.required.SameForwarding(previous.required),
		resumed:        p.required.ResumeSequence != previous.required.ResumeSequence,
	}
	if t.resumed || (t.SameGateways && t.SameForwarding && t.SameAdmission) {
		return t
	}
	// Compute once per distinct requested IP, independent of receiver count.
	// Keep duplicate-IP adapter identities until after this comparison.
	t.invalidPrimary = make(map[netip.Addr]bool, len(previous.Primary))
	for _, candidate := range previous.Primary {
		ip := candidate.IP
		if _, seen := t.invalidPrimary[ip]; seen {
			continue
		}
		t.invalidPrimary[ip] = (!t.SameAdmission && !samePrimaryBindings(previous.owners(ip), p.owners(ip))) ||
			!previous.required.SameSourceBindings(p.required, ip)
	}
	return t
}

func (p Plan) owners(ip netip.Addr) []Candidate {
	var result []Candidate
	for _, c := range p.Primary {
		if c.IP == ip {
			result = append(result, c)
		}
	}
	return result
}

func (t Transition) PreservesPrimary(ip netip.Addr) bool {
	return !t.resumed && !t.invalidPrimary[ip]
}

func (t Transition) PreservesHostOnly(ip netip.Addr) bool {
	return !t.resumed && len(t.previous[ip]) != 0 && slices.EqualFunc(t.previous[ip], t.next[ip], networkstate.Address.Equivalent)
}
