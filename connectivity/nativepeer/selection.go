package nativepeer

import (
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

// Host and STUN pairs can identify a socket without using a gateway lease.
type selectedPair struct {
	source  netip.Addr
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
		if fact.Endpoint.Protocol != protocol || (fact.External != local && fact.Endpoint.Local != local) {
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
	return selectedPair{source: base.Addr(), mapping: mapping}
}

func (n *NativePeerConnectivity) selectedSourcesLocked() socketauthority.SelectedSources {
	var selected socketauthority.SelectedSources
	for _, path := range n.paths {
		p := path.provider
		if path.retired || p == nil || !p.admittedDirect || !p.selected.source.IsValid() {
			continue
		}
		if selected == nil {
			selected = make(socketauthority.SelectedSources)
		}
		selected[p.claim] = p.selected.source
	}
	return selected
}

func (n *NativePeerConnectivity) withdrawPrunedLocked(changes socketauthority.BindingChanges) {
	for _, path := range n.paths {
		if path.provider == nil {
			continue
		}
		removed := changes.Pruned[path.provider.claim]
		for endpoint, id := range path.demandIDs {
			if slices.Contains(removed, endpoint.Local.Addr()) {
				n.config.Reachability.Withdraw(id)
				delete(path.demandIDs, endpoint)
			}
		}
	}
}
