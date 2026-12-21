package nativepeer

import (
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func (n *NativePeerConnectivity) pathEndpointsLocked(path *pathResources) []reachability.Endpoint {
	if path.lease == nil {
		return nil
	}
	var endpoints []reachability.Endpoint
	for _, local := range path.lease.Endpoints() {
		endpoints = append(endpoints, reachability.Endpoint{Generation: path.generation, Egress: n.egressLocked(local.Addr()), Local: local, Protocol: reachability.UDP})
	}
	for _, local := range path.lease.TCPEndpoints() {
		endpoints = append(endpoints, reachability.Endpoint{Generation: path.generation, Egress: n.egressLocked(local.Addr()), Local: local, Protocol: reachability.TCP})
	}
	return endpoints
}
func (n *NativePeerConnectivity) refreshDemandLocked(key pathKey, path *pathResources) {
	if n.config.Reachability == nil {
		return
	}
	for index, endpoint := range n.pathEndpointsLocked(path) {
		id := demandID(key, index)
		if !path.content {
			n.config.Reachability.Withdraw(id)
			continue
		}
		_ = n.config.Reachability.SetDemand(reachability.Demand{
			ID: id, Endpoint: endpoint, Until: n.config.Now().Add(reachability.DefaultDemandTTL), Content: true, Direct: path.direct,
			RetainLease: path.direct && path.mappedLocal == endpoint.Local && path.mappedProtocol == endpoint.Protocol,
		})
	}
}
func (n *NativePeerConnectivity) mappingFactsLocked(path *pathResources) []reachability.Fact {
	if n.config.Reachability == nil || path.lease == nil {
		return nil
	}
	var facts []reachability.Fact
	endpoints := n.pathEndpointsLocked(path)
	for _, fact := range n.config.Reachability.Facts() {
		if fact.Scope.Remote.IsValid() {
			continue
		}
		if slices.Contains(endpoints, fact.Endpoint) {
			facts = append(facts, fact)
		}
	}
	return facts
}
func (n *NativePeerConnectivity) mappedLocked(path *pathResources) []pionpeer.MappedEndpoint {
	var mapped []pionpeer.MappedEndpoint
	for _, fact := range n.mappingFactsLocked(path) {
		if fact.External == fact.Endpoint.Local {
			continue
		}
		protocol := "udp"
		if fact.Endpoint.Protocol == reachability.TCP {
			protocol = "tcp"
		}
		mapped = append(mapped, pionpeer.MappedEndpoint{Local: fact.Endpoint.Local, External: fact.External, Protocol: protocol})
	}
	return mapped
}

func (n *NativePeerConnectivity) syncMappingReadyLocked(key pathKey, path *pathResources) {
	var current map[reachability.Endpoint]netip.AddrPort
	var hostOpened bool
	for _, fact := range n.mappingFactsLocked(path) {
		// Native host facts exist even before a gateway has allowed ingress.
		if fact.GatewayID == "" {
			continue
		}
		if current == nil {
			current = make(map[reachability.Endpoint]netip.AddrPort)
		}
		current[fact.Endpoint] = fact.External
		if fact.External == fact.Endpoint.Local && path.permissions[fact.Endpoint] != fact.External {
			hostOpened = true
		}
	}
	// Translated siblings trickle into the running checklist. A newly open
	// host socket has no extra candidate to advertise, so it needs a wake.
	ready := len(current) > 0 && (len(path.permissions) == 0 || hostOpened)
	path.permissions = current
	if ready && path.content && !path.retired && !path.direct && path.generation == n.generation {
		n.notifyLocked(key.session, path, Change{NetworkGenerationID: path.generation, MappingReady: true})
	}
}

func (n *NativePeerConnectivity) mappingAvailable(fact reachability.Fact) {
	if fact.Scope.Remote.IsValid() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || fact.Endpoint.Generation != n.generation {
		return
	}
	for key, path := range n.paths {
		if path.retired || path.direct || !path.content || !slices.Contains(n.pathEndpointsLocked(path), fact.Endpoint) {
			continue
		}
		// Wake deferred attempts before a sibling's discovery window closes.
		// Recheck authority because the callback can race a withdrawal.
		n.syncMappingReadyLocked(key, path)
		if fact.External != fact.Endpoint.Local {
			path.refreshMappingsLocked()
		}
	}
}

// A new demand can reuse a lease during its cleanup grace period without
// another gateway reply. The provider deduplicates any previous advertisement.
func (path *pathResources) refreshMappingsLocked() {
	for attempt := range path.attempts {
		if attempt.refreshMappings != nil {
			attempt.refreshMappings()
		}
	}
}

// Notifications carry no authority. A queued wake can outlive a demand,
// a network generation or even a socket replacement on the same network.
func (p *PreparedAttempt) currentMappings(allocation *socketauthority.Lease) []pionpeer.MappedEndpoint {
	n := p.native
	n.mu.Lock()
	defer n.mu.Unlock()
	path := p.path
	if n.closed || p.ctx.Err() != nil || n.paths[p.key] != path || path.retired ||
		!path.content || path.direct || n.generation != p.snapshot.GenerationID() ||
		!path.lease.SameAllocation(allocation) {
		return nil
	}
	if path.remoteDemand {
		now := n.config.Now()
		if !now.Before(path.remoteExpires) || !now.Before(path.holdUntil) {
			return nil
		}
	}
	return n.mappedLocked(path)
}

func (n *NativePeerConnectivity) hasMappingLocked(path *pathResources) bool {
	for _, fact := range n.mappingFactsLocked(path) {
		if fact.GatewayID != "" {
			return true
		}
	}
	return false
}
