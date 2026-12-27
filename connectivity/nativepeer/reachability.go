package nativepeer

import (
	"log/slog"
	"slices"
	"time"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func (path *pathResources) activeContent(now time.Time) bool {
	return path.content && (!path.remoteDemand || (now.Before(path.remoteExpires) && now.Before(path.holdUntil)))
}

// Socket recovery can add endpoints to a live allocation. Only the first
// accepted demand for an eligible endpoint needs an early maintenance pass.
func (n *NativePeerConnectivity) refreshDemandLocked(key pathKey, path *pathResources) (added bool) {
	if n.config.Reachability == nil {
		return false
	}
	now := n.config.Now()
	if !path.activeContent(now) {
		n.withdrawReachabilityLocked(path)
		return false
	}
	direct := path.connected()
	for _, endpoint := range n.pathEndpointsLocked(path) {
		id, registered := path.demandIDs[endpoint]
		if !registered {
			id = demandID(key, endpoint)
		}
		err := n.config.Reachability.SetDemand(reachability.Demand{
			ID: id, Endpoint: endpoint, Until: now.Add(reachability.DefaultDemandTTL), Content: true, Direct: direct,
			RetainLease: direct && path.provider.selectedMapping() == endpoint,
		})
		if err != nil || registered {
			continue
		}
		if path.demandIDs == nil {
			path.demandIDs = make(map[reachability.Endpoint]string)
		}
		path.demandIDs[endpoint] = id
		if !direct && n.config.Reachability.HasApplicableGateway(endpoint) {
			added = true
			slog.Debug("gateway_demand_added", "generation", endpoint.Generation, "path", key.path,
				"egress", endpoint.Egress, "protocol", endpoint.Protocol, "local", endpoint.Local)
		}
	}
	return added
}

func (n *NativePeerConnectivity) publishEndpointsLocked(key pathKey, path *pathResources) {
	if n.refreshDemandLocked(key, path) {
		n.wakeMaintenance()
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
	var current pathPermissions
	for _, fact := range n.mappingFactsLocked(path) {
		// Native host facts exist even before a gateway has allowed ingress.
		if fact.GatewayID == "" {
			continue
		}
		if fact.External == fact.Endpoint.Local {
			current.host = true
		} else {
			current.translated = true
		}
	}
	// Emit at most one wake per permission kind (first translated mapping and
	// first host pinhole) regardless of arrival order: a late translated mapping
	// must still wake an idle/backing-off IPv4 peer after an earlier IPv6
	// pinhole, while additional GUA/protocol siblings stay coalesced.
	ready := (current.translated && !path.permissions.translated) || (current.host && !path.permissions.host)
	path.permissions = current
	if ready && path.activeContent(n.config.Now()) && !path.retired && !path.connected() {
		n.notifyLocked(key.session, path, Change{LocalMappingReady: true, NetworkGenerationID: path.generation})
	}
}

func (n *NativePeerConnectivity) mappingAvailable(fact reachability.Fact) {
	if fact.Scope.Remote.IsValid() {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	for key, path := range n.paths {
		if path.retired || path.connected() || !path.activeContent(n.config.Now()) || !slices.Contains(n.pathEndpointsLocked(path), fact.Endpoint) {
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
	if p := path.activeProvider(); p != nil {
		p.refreshMappings()
	}
}

// A provider callback can outlive a network generation or even a socket
// replacement on the same network.
func (p *PreparedAttempt) currentAllocationLocked(allocation *socketauthority.Lease) bool {
	n, path := p.native, p.path
	return !n.closed && n.paths[p.key] == path && !path.retired &&
		path.generation == p.generation && path.lease.SameAllocation(allocation)
}

// Notifications carry no authority. A queued wake can outlive a demand.
func (p *PreparedAttempt) currentMappings(allocation *socketauthority.Lease) []pionpeer.MappedEndpoint {
	n := p.native
	n.mu.Lock()
	defer n.mu.Unlock()
	path := p.path
	if p.ctx.Err() != nil || !p.currentAllocationLocked(allocation) || path.activeProvider() != p ||
		!path.activeContent(n.config.Now()) || path.connected() {
		return nil
	}
	return n.mappedLocked(path)
}

func includesPort(ports socketauthority.MappingPorts, e reachability.Endpoint) bool {
	return ports.Contains(e.Generation, e.Local, e.Protocol == reachability.TCP)
}

func (n *NativePeerConnectivity) retireMappingPortsLocked(ports socketauthority.MappingPorts) {
	if ports.Empty() || n.config.Reachability == nil {
		return
	}
	cleanup := n.config.Reachability.RetainBindings(func(e reachability.Endpoint) bool {
		return !includesPort(ports, e)
	})
	if cleanup && !n.closed {
		n.scheduleGraceReconcileLocked()
	}
}
