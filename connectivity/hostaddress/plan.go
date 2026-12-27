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
	bindingEvidence
}

// Older providers can still depend on sources outside the admission limit.
type bindingEvidence struct {
	primarySources networkstate.State
	standbys       map[netip.Addr][]networkstate.Address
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
	plan.primarySources = facts
	return plan
}

func (p bindingEvidence) sameStandby(other bindingEvidence, ip netip.Addr) bool {
	return slices.EqualFunc(p.standbys[ip], other.standbys[ip], networkstate.Address.Equivalent)
}

// Equivalent compares the choice and evidence for a fresh allocation.
func (p Plan) Equivalent(other Plan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary) &&
		p.primarySources.SameNetwork(other.primarySources) && p.sameStandby(other.bindingEvidence, p.HostOnly.IP)
}

// Ranking can change even when every binding is still valid. Compare the
// selected interfaces before collapsing duplicate IPs for socket admission.
func samePrimaryCandidates(a, b []Candidate) bool {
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
	previous, next                              bindingEvidence
}

// Only a LAN with no primary must reserve its standby up front.
func (s Selection) SameAdmission(other Selection) bool {
	return samePrimaryCandidates(s.Primary, other.Primary) && (len(s.Primary) > 0 || s.HostOnly == other.HostOnly)
}

func (p Plan) TransitionFrom(previous Plan) Transition {
	return Transition{
		previous: previous.bindingEvidence, next: p.bindingEvidence,
		SameGateways:   p.primarySources.SameGatewayInputs(previous.primarySources),
		SameAdmission:  p.SameAdmission(previous.Selection),
		SameForwarding: p.primarySources.SameForwarding(previous.primarySources),
	}
}

func (t Transition) PreservesPrimary(ip netip.Addr) bool {
	// Admission may change even when all adapters, grants and exits survive.
	// The socket owner supplies the actual source, including older generations.
	return (t.SameGateways && t.SameForwarding) ||
		t.previous.primarySources.SameSourceBindings(t.next.primarySources, ip)
}

func (t Transition) PreservesHostOnly(ip netip.Addr) bool {
	return t.previous.primarySources.ResumeSequence == t.next.primarySources.ResumeSequence &&
		len(t.previous.standbys[ip]) != 0 && t.previous.sameStandby(t.next, ip)
}
