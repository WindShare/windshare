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
	path    networkstate.BoundPath
	mapping reachability.Endpoint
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
	p.selected = resolveSelectedPair(*pair, p.allocation, n.mappingFactsLocked(p.path))
}

func resolveSelectedPair(pair pionpeer.PairFacts, lease *socketauthority.Lease, facts []reachability.Fact) selectedPair {
	ip, err := netip.ParseAddr(pair.LocalAddress)
	if err != nil || pair.LocalPort == 0 {
		return selectedPair{}
	}
	var protocol reachability.Protocol
	var sockets []netip.AddrPort
	switch pair.Protocol {
	case "udp":
		protocol, sockets = reachability.UDP, lease.Endpoints()
	case "tcp":
		protocol, sockets = reachability.TCP, lease.TCPEndpoints()
	default:
		return selectedPair{}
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
			return selectedPair{}
		}
		base, mapping = fact.Endpoint.Local, fact.Endpoint
	}
	if !slices.Contains(sockets, base) {
		return selectedPair{}
	}
	path := networkstate.BoundPath{Source: base.Addr()}
	// An unresolved mDNS name can still identify a local socket for pruning
	// backups, but it cannot prove that a redirect missed the selected peer.
	if remote, err := netip.ParseAddr(pair.RemoteAddress); err == nil && pair.RemotePort != 0 {
		path.Destination = remote.Unmap()
	}
	return selectedPair{path: path, mapping: mapping}
}

func (n *NativePeerConnectivity) preservedSelectionsLocked(change hostaddress.Transition) socketauthority.PreservedSelections {
	var selected socketauthority.PreservedSelections
	for key, path := range n.paths {
		p := path.provider
		if path.retired || p == nil || !p.admittedDirect || !p.selected.path.Source.IsValid() {
			continue
		}
		pair := p.selected
		source := pair.path.Source
		if path.lease.HostOnly() == source {
			if !change.PreservesHostOnly(source) {
				continue
			}
		} else if !change.PreservesPrimary(source) {
			continuity := change.ComparePath(pair.path)
			// Even a stable forwarding decision cannot replace a lost port
			// mapping. Its public address alone cannot identify the old router.
			if pair.mapping.Local.IsValid() && !change.PreservesSourceGateways(source) {
				continuity = networkstate.PathUnconfirmed
			}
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
