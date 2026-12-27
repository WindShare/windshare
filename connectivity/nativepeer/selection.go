package nativepeer

import (
	"log/slog"
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

// Host and STUN pairs can identify a socket without using a gateway lease.
type selectedPair struct {
	path       networkstate.BoundPath
	route      networkstate.PathObservation
	advertised netip.AddrPort
	mapping    reachability.MappingBinding
}

func (p *PreparedAttempt) selectedMapping() reachability.Endpoint {
	if p.selected == nil {
		return reachability.Endpoint{}
	}
	return p.selected.mapping.Endpoint
}

func (p *PreparedAttempt) recordSelectedPair(pair *pionpeer.PairFacts) {
	if pair == nil {
		return
	}
	n := p.native
	n.mu.Lock()
	defer n.mu.Unlock()
	if p.path.activeProvider() != p {
		return
	}
	// A new pair replaces all evidence from its predecessor, even when
	// its local base cannot be determined (for example, active ICE-TCP).
	mappings := n.config.Reachability.MappingsForSelection(n.pathEndpointsLocked(p.path))
	selected := resolveSelectedPair(*pair, p.allocation, mappings)
	if selected == nil || !selected.path.Destination.IsValid() {
		p.setSelectedLocked(selected, pair.Protocol)
		return
	}
	if n.pathLookup != nil {
		// Publish the new socket immediately, retaining any possible mapping
		// until the lookup confirms that this pair bypasses the router.
		p.setSelectedLocked(selected, pair.Protocol)
		observation := n.lastObservation
		route, current := p.lookupSelectedRouteLocked(selected)
		if !current {
			slog.Debug("direct_selected_route_superseded", "session", p.key.session, "path", p.key.path,
				"attempt", p.request.Binding.AttemptID, "observation", observation, "current", n.lastObservation)
			return
		}
		selected.route = route
		slog.Debug("direct_selected_route_observed", "generation", p.generation, "observation", n.lastObservation,
			"session", p.key.session, "path", p.key.path, "attempt", p.request.Binding.AttemptID,
			"known", route.Known(), "on_link", route.OnLink())
	} else {
		selected.route = n.addresses.inputs.ObservePath(selected.path, nil)
	}
	// A translated address can be selected even for a nearby peer.
	if selected.advertised == selected.mapping.Endpoint.Local && selected.route.OnLink() {
		local := *selected
		local.mapping = reachability.MappingBinding{}
		selected = &local
	}
	p.setSelectedLocked(selected, pair.Protocol)
}

func (p *PreparedAttempt) lookupSelectedRouteLocked(pair *selectedPair) (networkstate.PathObservation, bool) {
	n := p.native
	sample := func(plan hostaddress.Plan) (networkstate.PathObservation, bool) {
		n.mu.Unlock()
		route := plan.ObservePath(pair.path, n.pathLookup)
		n.mu.Lock()
		return route, p.selected == pair && p.path.activeProvider() == p
	}
	before, start := n.addresses.inputs, n.lastObservation
	route, current := sample(before)
	if !current || start == n.lastObservation || !route.Known() {
		return route, current
	}
	after, end := n.addresses.inputs, n.lastObservation
	change := after.TransitionFrom(before)
	// A single rank change is harmless. Across a gap the route may have
	// changed and returned while the system lookup was outside the lock.
	if end == start+1 && !p.path.needsRouteCheck(change, change.DestinationChanges(), pair.path.Source, route) {
		return route, true
	}
	// Reconfirm once. Never let continuous changes stall ICE callbacks or
	// let a fresh lookup stand in for a different pre-change route.
	next, current := sample(after)
	return next, current && n.lastObservation == end && change.ComparePath(route, next) == networkstate.PathPreserved
}

func (p *PreparedAttempt) setSelectedLocked(selected *selectedPair, protocol string) {
	previous := p.selectedMapping()
	p.selected = selected
	if next := p.selectedMapping(); p.admittedDirect && previous != next {
		// A deferred maintenance pass can miss the last instant of idle grace.
		p.native.refreshDemandLocked(p.key, p.path)
		slog.Debug("direct_selected_mapping_changed", "generation", p.generation, "session", p.key.session,
			"path", p.key.path, "attempt", p.request.Binding.AttemptID, "protocol", protocol,
			"previous_egress", previous.Egress, "next_egress", next.Egress)
	}
}

func resolveSelectedPair(pair pionpeer.PairFacts, lease *socketauthority.Lease, facts []reachability.Fact) *selectedPair {
	ip, err := netip.ParseAddr(pair.LocalAddress)
	if err != nil || pair.LocalPort == 0 {
		return nil
	}
	var protocol reachability.Protocol
	var sockets []netip.AddrPort
	switch pair.Protocol {
	case "udp":
		protocol, sockets = reachability.UDP, lease.Endpoints()
	case "tcp":
		protocol, sockets = reachability.TCP, lease.TCPEndpoints()
	default:
		return nil
	}
	local := netip.AddrPortFrom(ip.Unmap(), pair.LocalPort)
	base := pair.LocalBase
	if !base.IsValid() && slices.Contains(sockets, local) {
		base = local
	}
	var mapping reachability.MappingBinding
	for _, fact := range facts {
		if fact.GatewayID == "" || fact.Endpoint.Protocol != protocol || (fact.External != local && fact.Endpoint.Local != local) {
			continue
		}
		// Different routers can advertise the same public tuple. Only a
		// unique base can justify discarding another socket in the set.
		if base.IsValid() && base != fact.Endpoint.Local {
			if pair.LocalBase.IsValid() {
				continue
			}
			return nil
		}
		base, mapping = fact.Endpoint.Local, fact.MappingBinding
	}
	if !slices.Contains(sockets, base) {
		return nil
	}
	path := networkstate.BoundPath{Source: base.Addr(), Destination: pair.DestinationIP()}
	return &selectedPair{path: path, advertised: local, mapping: mapping}
}

func (path *pathResources) admittedSelection() *selectedPair {
	if path.retired || path.provider == nil || !path.provider.admittedDirect {
		return nil
	}
	return path.provider.selected
}

// Either kind of binding can lose a connected prefix while the selected
// peer stays reachable. Only that owner may use the narrower route proof.
func (path *pathResources) bindingPreserved(change hostaddress.Transition, source netip.Addr) bool {
	if path.lease.HostOnly() == source {
		return change.PreservesHostOnly(source)
	}
	return change.PreservesPrimary(source)
}

func (path *pathResources) needsRouteCheck(change hostaddress.Transition, destinations networkstate.DestinationChanges,
	source netip.Addr, route networkstate.PathObservation) bool {
	if !path.bindingPreserved(change, source) {
		return true
	}
	if route.Known() {
		return destinations.Affects(source)
	}
	return destinations.RequiresProof(source)
}

// Each selection gets its own identity, even when ICE reselects a familiar
// tuple. A late result cannot vouch for a replacement owner or pair.
type routeChecks map[*selectedPair]networkstate.PathObservation

func (n *NativePeerConnectivity) checkRoutesLocked(plan hostaddress.Plan, change hostaddress.Transition) routeChecks {
	var checks routeChecks
	var destinations networkstate.DestinationChanges
	if n.pathLookup != nil && len(n.paths) != 0 {
		destinations = change.DestinationChanges()
	}
	for _, path := range n.paths {
		pair := path.admittedSelection()
		if pair == nil {
			continue
		}
		if !path.needsRouteCheck(change, destinations, pair.path.Source, pair.route) {
			continue
		}
		if checks == nil {
			checks = make(routeChecks)
		}
		checks[pair] = pair.route
	}
	if len(checks) == 0 {
		return nil
	}
	if n.pathLookup != nil {
		n.mu.Unlock()
		defer n.mu.Lock()
	}
	for pair, previous := range checks {
		// A current lookup cannot supply a missing pre-change baseline.
		if previous.Known() {
			checks[pair] = plan.ObservePath(pair.path, n.pathLookup)
		}
	}
	return checks
}

func (n *NativePeerConnectivity) selectionDecisionsLocked(change hostaddress.Transition, checks routeChecks, mappings reachability.RetainedMappings) socketauthority.SelectionDecisions {
	var selected socketauthority.SelectionDecisions
	for key, path := range n.paths {
		pair := path.admittedSelection()
		if pair == nil {
			continue
		}
		p := path.provider
		source := pair.path.Source
		if selected == nil {
			selected = make(socketauthority.SelectionDecisions)
		}
		// ICE may have reselected while the lookup ran. A replacement can
		// rely on an intact local binding, never on its predecessor's proof.
		bound := path.bindingPreserved(change, source)
		if next, checked := checks[pair]; checked || !bound {
			continuity := change.ComparePath(pair.route, next)
			mapped := pair.mapping.Endpoint.Local.IsValid()
			lostMapping := mapped && !mappings.Preserves(pair.mapping)
			slog.Debug("direct_selected_path_checked", "generation", p.generation, "observation", n.lastObservation,
				"session", key.session, "path", key.path, "attempt", p.request.Binding.AttemptID,
				"binding_preserved", bound, "continuity", continuity, "mapped", mapped, "lost_mapping", lostMapping)
			if continuity != networkstate.PathPreserved || lostMapping {
				selected.Recover(p.claim)
				continue
			}
		}
		selected.Preserve(p.claim, source)
	}
	return selected
}

func (n *NativePeerConnectivity) reconcileMappingBindingsLocked(mappings reachability.RetainedMappings, lost socketauthority.MappingPorts) {
	n.retireMappingPortsLocked(lost)
	for _, path := range n.paths {
		for endpoint := range path.demandIDs {
			if includesPort(lost, endpoint) || !mappings.PreservesEndpoint(endpoint) {
				delete(path.demandIDs, endpoint)
			}
		}
	}
}
