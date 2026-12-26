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
	attempted  map[Service]bool
	canAdvance map[Service]bool
	cachedRead cachedProbeState
}

func (p *probePlan) start(target probeTarget) {
	switch target.source {
	case probeCacheHit:
		p.cachedRead = cachedProbeRunning
	case probeCachedRetry:
		// Consume the retry before dispatch so another failure cannot replay it.
		p.cachedRead = cachedProbeSettled
		delete(p.canAdvance, target.Service)
	}
	if p.attempted == nil {
		p.attempted = make(map[Service]bool)
	}
	p.attempted[target.Service] = true
}

func (p *probePlan) finish(service, cached Service, err error) {
	if p.cachedRead == cachedProbeRunning && service == cached {
		p.cachedRead = cachedProbeSettled
		if transientProbeError(err) {
			p.cachedRead = cachedProbeRetryable
		}
	}
	if err != nil && allowsLocationProbe(err) {
		if p.canAdvance == nil {
			p.canAdvance = make(map[Service]bool)
		}
		p.canAdvance[service] = true
	}
}

func (p *probePlan) next(services discoveredServices, local netip.Addr, cached Service) (probeTarget, bool) {
	// Prefer what is known now. Waiting for SSDP completion would delay the
	// first working service even on gateways with a single description.
	for _, primary := range services.primaries {
		if !p.attempted[primary] && primary.supports(local) {
			return probeTarget{Service: primary, source: probePrimary}, true
		}
	}

	retryAllowed := p.cachedRead == cachedProbeRetryable
	rediscovered := false
	for _, primary := range services.primaries {
		previous := primary
		seenCached := primary == cached
		for _, alternate := range services.locations[primary] {
			if !p.canAdvance[previous] {
				break
			}
			if !p.attempted[alternate] {
				return probeTarget{Service: alternate, source: probeLocation}, true
			}
			previous = alternate
			seenCached = seenCached || alternate == cached
		}
		if seenCached {
			rediscovered = true
			// The cache hit can also be a LOCATION of another primary.
			// No declaration can override a pending sibling in another group.
			if previous != cached && !p.canAdvance[previous] {
				retryAllowed = false
			}
		}
	}
	if rediscovered && retryAllowed {
		return probeTarget{Service: cached, source: probeCachedRetry}, true
	}
	return probeTarget{}, false
}
