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
	mapping    reachability.Endpoint
}

func (p *PreparedAttempt) selectedMapping() reachability.Endpoint {
	if p.selected == nil {
		return reachability.Endpoint{}
	}
	return p.selected.mapping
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
	plan, observation := n.addresses.inputs, n.lastObservation
	if n.pathLookup != nil {
		// Publish the new socket immediately, retaining any possible mapping
		// until the lookup confirms that this pair bypasses the router.
		p.setSelectedLocked(selected, pair.Protocol)
		n.mu.Unlock()
		route := plan.ObservePath(selected.path, n.pathLookup)
		n.mu.Lock()
		if p.selected != selected || p.path.activeProvider() != p || n.lastObservation != observation {
			return
		}
		selected.route = route
		slog.Debug("direct_selected_route_observed", "generation", p.generation, "observation", observation,
			"session", p.key.session, "path", p.key.path, "attempt", p.request.Binding.AttemptID,
			"known", route.Known(), "on_link", route.OnLink())
	} else {
		selected.route = plan.ObservePath(selected.path, nil)
	}
	// A translated address can be selected even for a nearby peer.
	if selected.advertised == selected.mapping.Local && selected.route.OnLink() {
		local := *selected
		local.mapping = reachability.Endpoint{}
		selected = &local
	}
	p.setSelectedLocked(selected, pair.Protocol)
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
	var mapping reachability.Endpoint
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
		base, mapping = fact.Endpoint.Local, fact.Endpoint
	}
	if !slices.Contains(sockets, base) {
		return nil
	}
	path := networkstate.BoundPath{Source: base.Addr()}
	// An unresolved mDNS name can still identify a local socket for pruning
	// backups, but it cannot prove that a redirect missed the selected peer.
	if remote, err := netip.ParseAddr(pair.RemoteAddress); err == nil && pair.RemotePort != 0 {
		path.Destination = remote.Unmap()
	}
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

// Each selection gets its own identity, even when ICE reselects a familiar
// tuple. A late result cannot vouch for a replacement owner or pair.
type routeChecks map[*selectedPair]networkstate.PathObservation

func (n *NativePeerConnectivity) checkRoutesLocked(plan hostaddress.Plan, change hostaddress.Transition) routeChecks {
	var checks routeChecks
	for _, path := range n.paths {
		pair := path.admittedSelection()
		if pair == nil || !pair.route.Known() {
			continue
		}
		src := pair.path.Source
		if path.bindingPreserved(change, src) {
			continue
		}
		// A stable forwarding decision cannot replace a lost port mapping.
		// Without its original grant there is no path exception to verify.
		if pair.mapping.Local.IsValid() && !change.PreservesSourceGateways(src) {
			continue
		}
		if checks == nil {
			checks = make(routeChecks)
		}
		checks[pair] = networkstate.PathObservation{}
	}
	if len(checks) == 0 {
		return nil
	}
	if n.pathLookup != nil {
		n.mu.Unlock()
		defer n.mu.Lock()
	}
	for pair := range checks {
		checks[pair] = plan.ObservePath(pair.path, n.pathLookup)
	}
	return checks
}

func (n *NativePeerConnectivity) preservedSelectionsLocked(change hostaddress.Transition, checks routeChecks) socketauthority.PreservedSelections {
	var selected socketauthority.PreservedSelections
	for key, path := range n.paths {
		pair := path.admittedSelection()
		if pair == nil {
			continue
		}
		p := path.provider
		source := pair.path.Source
		if !path.bindingPreserved(change, source) {
			continuity := change.ComparePath(pair.route, checks[pair])
			slog.Debug("direct_selected_path_checked", "generation", p.generation, "observation", n.lastObservation,
				"session", key.session, "path", key.path, "attempt", p.request.Binding.AttemptID,
				"continuity", continuity, "mapped", pair.mapping.Local.IsValid())
			if continuity != networkstate.PathPreserved {
				continue
			}
		}
		if selected == nil {
			selected = make(socketauthority.PreservedSelections)
		}
		selected[p.claim] = source
	}
	return selected
}

func (n *NativePeerConnectivity) reconcileMappingBindingsLocked(change hostaddress.Transition, changes socketauthority.BindingChanges) {
	preserved := make(map[netip.Addr]bool)
	keep := func(endpoint reachability.Endpoint) bool {
		if changes.LostPort(endpoint.Generation, endpoint.Local, endpoint.Protocol == reachability.TCP) {
			return false
		}
		ip := endpoint.Local.Addr()
		valid, checked := preserved[ip]
		if !checked {
			valid = change.PreservesSourceGateways(ip)
			preserved[ip] = valid
		}
		return valid
	}
	n.config.Reachability.RetainBindings(keep)
	for _, path := range n.paths {
		for endpoint := range path.demandIDs {
			if !keep(endpoint) {
				delete(path.demandIDs, endpoint)
			}
		}
	}
}
