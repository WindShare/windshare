package upnp

import (
	"net/netip"
	"slices"
)

// The shared scan records discovery order, including LOCATIONs contributed
// by later descriptions of an already published primary.
type discoveredServices struct {
	primaries []Service
	locations map[Service][]Service
}

func (d *discoveredServices) add(batch []serviceCandidate) bool {
	changed := false
	for _, candidate := range batch {
		primary := candidate.Service
		if !slices.Contains(d.primaries, primary) {
			d.primaries = append(d.primaries, primary)
			changed = true
		}
		if candidate.locationURL == "" {
			continue
		}
		alternate := primary
		alternate.URL = candidate.locationURL
		if alternate == primary || slices.Contains(d.locations[primary], alternate) {
			continue
		}
		if d.locations == nil {
			d.locations = make(map[Service][]Service)
		}
		d.locations[primary] = append(d.locations[primary], alternate)
		changed = true
	}
	return changed
}

// A description confirms the cached endpoint's identity even when a failed
// read stops traversal before its position in the LOCATION chain.
func (d discoveredServices) contains(service Service) bool {
	if slices.Contains(d.primaries, service) {
		return true
	}
	for _, locations := range d.locations {
		if slices.Contains(locations, service) {
			return true
		}
	}
	return false
}

type probeSource uint8

const (
	probePrimary probeSource = iota
	probeLocation
	probeCacheHit
	probeCachedRetry
)

type probeTarget struct {
	Service
	source probeSource
}

type probeState uint8

const (
	probeUnseen probeState = iota
	probePending
	probeComplete
	probeLocationAllowed
)

type cachedProbeState uint8

const (
	cachedProbeSettled cachedProbeState = iota
	cachedProbeRunning
	cachedProbeRetryable
)

// History belongs to one Create, even when TCP and UDP share discovery.
// Starting a read prevents duplicates. Only its explicit rejection can
// authorize the next address, irrespective of how this service was found.
type probePlan struct {
	reads      map[Service]probeState
	cachedRead cachedProbeState
}

func (p *probePlan) start(target probeTarget) {
	switch target.source {
	case probeCacheHit:
		p.cachedRead = cachedProbeRunning
	case probeCachedRetry:
		// Consume the retry before dispatch so another failure cannot replay it.
		p.cachedRead = cachedProbeSettled
	}
	if p.reads == nil {
		p.reads = make(map[Service]probeState)
	}
	p.reads[target.Service] = probePending
}

func (p *probePlan) finish(service, cached Service, err error) {
	if p.cachedRead == cachedProbeRunning && service == cached {
		p.cachedRead = cachedProbeSettled
		if transientProbeError(err) {
			p.cachedRead = cachedProbeRetryable
		}
	}
	if err != nil && allowsLocationProbe(err) {
		p.reads[service] = probeLocationAllowed
	} else {
		p.reads[service] = probeComplete
	}
}

func (p *probePlan) pending(service Service) bool {
	return p.reads[service] == probePending
}

// A cache hit can precede discovery, and another description can list a
// LOCATION as a primary. Check every known group containing the endpoint
// so a second read slot stays available for an independent WAN.
func (p *probePlan) siblingPending(services discoveredServices, service Service) bool {
	for primary, locations := range services.locations {
		if primary != service && !slices.Contains(locations, service) {
			continue
		}
		if p.pending(primary) || slices.ContainsFunc(locations, p.pending) {
			return true
		}
	}
	return false
}

func (p *probePlan) next(services discoveredServices, local netip.Addr, cached Service) (probeTarget, bool) {
	// Prefer what is known now. Waiting for SSDP completion would delay the
	// first working service even on gateways with a single description.
	for _, primary := range services.primaries {
		if p.reads[primary] == probeUnseen && primary.supports(local) && !p.siblingPending(services, primary) {
			return probeTarget{Service: primary, source: probePrimary}, true
		}
	}

	for _, primary := range services.primaries {
		previous := primary
		for _, alternate := range services.locations[primary] {
			if p.reads[previous] != probeLocationAllowed {
				break
			}
			if p.reads[alternate] == probeUnseen && !p.siblingPending(services, alternate) {
				return probeTarget{Service: alternate, source: probeLocation}, true
			}
			previous = alternate
		}
	}
	if p.cachedRead == cachedProbeRetryable && services.contains(cached) && !p.siblingPending(services, cached) {
		return probeTarget{Service: cached, source: probeCachedRetry}, true
	}
	return probeTarget{}, false
}
