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

// A selected path can outlive a source's eligibility for public discovery.
// Both views include sources outside the admission limit of a fresh plan.
type bindingEvidence struct {
	observed       networkstate.State
	primarySources networkstate.State
}

func PlanFor(snapshot networkstate.Snapshot) Plan {
	facts := snapshot.State()
	selection, routes := selectCandidates(facts.Addresses, facts.CandidateRoutes())
	evidence := bindingEvidence{observed: facts, primarySources: facts}
	// Non-ICE addresses such as link-local IPv6 can supply gateway discovery.
	hostOnly := func(a networkstate.Address) bool {
		return routes.hostOnly(Candidate{IP: a.IP, InterfaceIndex: a.InterfaceIndex})
	}
	if slices.ContainsFunc(facts.Addresses, hostOnly) {
		evidence.primarySources.Addresses = slices.DeleteFunc(slices.Clone(facts.Addresses), hostOnly)
	}
	return Plan{Selection: selection, bindingEvidence: evidence}
}

// Equivalent compares the choice and evidence for a fresh allocation.
func (p Plan) Equivalent(other Plan) bool {
	return p.HostOnly == other.HostOnly && slices.Equal(p.Primary, other.Primary) &&
		p.primarySources.SameNetwork(other.primarySources) &&
		(!p.HostOnly.IP.IsValid() || p.observed.SameHostBinding(other.observed, p.HostOnly.IP))
}

func (p Plan) ObservePath(path networkstate.BoundPath, lookup networkstate.PathLookup) networkstate.PathObservation {
	return p.observed.ObservePath(path, lookup)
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
	// A former primary can survive solely for its selected peer. Two public
	// plans that both omit it cannot establish that its socket is reusable.
	if !slices.ContainsFunc(t.next.primarySources.Addresses, func(a networkstate.Address) bool { return a.IP == ip }) {
		return false
	}
	// Admission may change even when all adapters, grants and exits survive.
	// The socket owner supplies the actual source, including older generations.
	return t.SamePrimaryBindings() ||
		t.previous.primarySources.SameSourceBindings(t.next.primarySources, ip)
}

func (t Transition) ComparePath(old, next networkstate.PathObservation) networkstate.PathContinuity {
	return t.previous.observed.ComparePath(t.next.observed, old, next)
}

func (t Transition) DestinationChanges() networkstate.DestinationChanges {
	return t.previous.observed.DestinationChanges(t.next.observed)
}

func (t Transition) PreservesSourceGateways(ip netip.Addr) bool {
	return t.SameGateways || t.previous.primarySources.RetainsSourceGateways(t.next.primarySources, ip)
}

func (t Transition) PreservesMappingRoute(ip netip.Addr, index int, router netip.Addr) bool {
	return t.previous.primarySources.RetainsMappingRoute(t.next.primarySources, ip, index, router)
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
			slices.ContainsFunc(after.Addresses, source.SameAttachment) &&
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
	return networkstate.IsGlobalIPv6(ip) && t.previous.observed.SameHostBinding(t.next.observed, ip)
}
