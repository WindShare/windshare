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
	localIPv6      map[netip.Addr][]networkstate.Address
}

func PlanFor(snapshot networkstate.Snapshot) Plan {
	facts := snapshot.State()
	selection, routes := selectCandidates(facts.Addresses, facts.CandidateRoutes())
	plan := Plan{Selection: selection}
	// A host-only socket still depends on the same adapters after its IP
	// gains a public exit. Socket admission can collapse duplicate IPs.
	for _, a := range facts.Addresses {
		if !networkstate.IsGlobalIPv6(a.IP) {
			continue
		}
		if plan.localIPv6 == nil {
			plan.localIPv6 = make(map[netip.Addr][]networkstate.Address)
		}
		plan.localIPv6[a.IP] = append(plan.localIPv6[a.IP], a)
	}
	// Non-ICE addresses such as link-local IPv6 can supply gateway discovery.
	facts.Addresses = slices.DeleteFunc(facts.Addresses, func(a networkstate.Address) bool {
		return routes.hostOnly(Candidate{IP: a.IP, InterfaceIndex: a.InterfaceIndex})
	})
	plan.primarySources = facts
	return plan
}

func (p bindingEvidence) sameLocalIPv6(other bindingEvidence, ip netip.Addr) bool {
	return slices.EqualFunc(p.localIPv6[ip], other.localIPv6[ip], networkstate.Address.Equivalent)
}

// Equivalent compares the choice and evidence for a fresh allocation.
func (p Plan) Equivalent(other Plan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary) &&
		p.primarySources.SameNetwork(other.primarySources) && p.sameLocalIPv6(other.bindingEvidence, p.HostOnly.IP)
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

func (t Transition) SamePrimaryBindings() bool {
	return t.SameGateways && t.SameForwarding
}

func (t Transition) PreservesPrimary(ip netip.Addr) bool {
	// Admission may change even when all adapters, grants and exits survive.
	// The socket owner supplies the actual source, including older generations.
	return t.SamePrimaryBindings() ||
		t.previous.primarySources.SameSourceBindings(t.next.primarySources, ip)
}

func (t Transition) ComparePath(path networkstate.BoundPath) networkstate.PathContinuity {
	return t.previous.primarySources.ComparePath(t.next.primarySources, path)
}

func (t Transition) PreservesSourceGateways(ip netip.Addr) bool {
	return t.SameGateways || t.previous.primarySources.RetainsSourceGateways(t.next.primarySources, ip)
}

// Forwarding rank and unrelated exits can change without moving the
// gateway. Require a continuous local attachment to this specific hop.
func (t Transition) PreservesGateway(index int, router netip.Addr) bool {
	before, after := t.previous.primarySources, t.next.primarySources
	if before.ResumeSequence != after.ResumeSequence || !router.IsValid() {
		return false
	}
	onRouter := func(state networkstate.State, ip netip.Addr) bool {
		return slices.ContainsFunc(state.Routes, func(route networkstate.Route) bool {
			return route.Gateway == router && route.AppliesTo(index, ip)
		})
	}
	for _, source := range before.Addresses {
		if source.InterfaceIndex == index && source.IP.Is4() == router.Is4() &&
			slices.ContainsFunc(after.Addresses, source.Equivalent) &&
			onRouter(before, source.IP) && onRouter(after, source.IP) {
			return true
		}
	}
	return false
}

func (t Transition) GainsPrimaryExit(ip netip.Addr) bool {
	return t.next.primarySources.GainsExit(t.previous.primarySources, ip)
}

func (t Transition) PreservesHostOnly(ip netip.Addr) bool {
	return t.previous.primarySources.ResumeSequence == t.next.primarySources.ResumeSequence &&
		len(t.previous.localIPv6[ip]) != 0 && t.previous.sameLocalIPv6(t.next, ip)
}
