package reachability

// An empty service identifies a router-wide dispute or a protocol that
// cannot choose a WAN. Neither can establish independent port ownership.
func (port ServicePort) AppliesTo(serviceID string) bool {
	return port.ServiceID == "" || serviceID == "" || port.ServiceID == serviceID
}

func (request Request) PortExcluded(serviceID string, port uint16) bool {
	for _, entry := range request.ExcludedPorts {
		if entry.ExternalPort == port && entry.AppliesTo(serviceID) {
			return true
		}
	}
	return false
}

func (target holdKey) sameTransport(key resourceKey) bool {
	return target.endpoint.Protocol == key.endpoint.Protocol &&
		target.endpoint.Local.Addr().Is4() == key.endpoint.Local.Addr().Is4()
}

// One listener's random alternate may be a different listener's preferred port.
// Snapshot under the authority lock before dispatching any gateway I/O.
func (records routerHolds) excludedPorts(key resourceKey) []ServicePort {
	var ports []ServicePort
	for target := range records {
		if target.ExternalPort != 0 && target.sameTransport(key) {
			ports = append(ports, target.ServicePort)
		}
	}
	return ports
}

// Two listeners can enter the gateway window before either sees the other's
// rejection. Their shared reservation must clear with one vacancy check.
func (records routerHolds) rejected(key resourceKey, port ServicePort) bool {
	for target := range records {
		if target.ServicePort == port && target.sameTransport(key) {
			return true
		}
	}
	return false
}

// Rejections survive fallback, even if its lease is granted or rolled back.
func (a *Authority) retainRejections(request Request, result gatewayResult) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || request.Endpoint.Generation <= a.retiredThrough {
		return
	}
	key := resourceKey{endpoint: request.Endpoint, scope: request.Scope}
	group := result.routers()
	after := a.config.Now().Add(request.Lifetime)
	for _, rejected := range result.RejectedPorts {
		target := holdKey{resourceKey: key, ServicePort: rejected.ServicePort}
		a.holds.put(target, group, creationHold{checkAfter: after, checkAbsent: rejected.CheckAbsent, rejectedBy: result.gateway})
	}
}
