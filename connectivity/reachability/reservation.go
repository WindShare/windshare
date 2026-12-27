package reachability

import "time"

// A catalog refresh may replace the UPnP client and move its slot. Only
// the candidate serving the rejected WAN can benefit from a vacancy.
type portService interface {
	ServesPortMapping(serviceID string) bool
}

func (p *creationPlan) reopenPort(origin *gatewayCandidate, serviceID string) {
	if original := p.slotFor(origin); original != nil {
		original.pending = creationTarget{gateway: origin}
		return
	}
	for i := range p.slots {
		slot := &p.slots[i]
		candidate := slot.candidate
		if candidate.router != origin.router {
			continue
		}
		service, ok := candidate.Gateway.(portService)
		if ok && service.ServesPortMapping(serviceID) {
			slot.pending = creationTarget{gateway: candidate}
			return
		}
	}
}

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
	return target.endpoint.Protocol == key.endpoint.Protocol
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

// Caller holds a.mu. A renewal retires its handle under the same lock.
// Creation must keep rejections even if a later grant needs rollback.
func (a *Authority) retainRejections(key resourceKey, result gatewayResult, now time.Time) {
	if a.closed || key.endpoint.Generation <= a.retiredThrough {
		return
	}
	group := result.routers()
	after := now.Add(a.config.LeaseTTL)
	for _, rejected := range result.RejectedPorts {
		target := holdKey{resourceKey: key, ServicePort: rejected.ServicePort}
		a.holds.put(target, group, creationHold{checkAfter: after, checkAbsent: rejected.CheckAbsent, rejectedBy: result.gateway})
	}
}
