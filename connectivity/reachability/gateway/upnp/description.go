package upnp

import (
	"io"
	"net/netip"
	"net/url"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const maxServices = 8

// A control reference only acquires a gateway and an absolute URL after
// the complete document has established whether URLBase can be used.
type deviceDescription struct {
	base     descriptionField
	services []serviceDeclaration
	rejected serviceRejections
}

type serviceDeclaration struct {
	kind, control string
}

// A LOCATION alternative belongs to discovery only. A lease and the
// confirmed-service cache must retain exactly the endpoint that worked.
type serviceCandidate struct {
	Service
	locationURL string
}

type resolvedDescription struct {
	services []serviceCandidate
	base     baseDecision
	rejected serviceRejections
}

type serviceRejections struct {
	ipv4, ipv6, unknown int
}

func (s *serviceRejections) record(kind string) {
	switch {
	case isIPv4MappingService(kind):
		s.ipv4++
	case kind == WANIPv6Firewall:
		s.ipv6++
	default:
		s.unknown++
	}
}

func (s serviceRejections) affects(gateway netip.Addr) bool {
	return s.unknown > 0 || (gateway.Is4() && s.ipv4 > 0) || (gateway.Is6() && s.ipv6 > 0)
}

type baseDecision uint8

const (
	baseAbsent baseDecision = iota
	baseSelected
	baseEmpty
	baseMalformed
	baseRejected
)

func (route upnpRoute) resolveDescription(reader io.Reader, location string) (resolvedDescription, error) {
	fallback, ok := parseControlURL(location, route.gateway)
	if !ok {
		return resolvedDescription{}, r.ErrInvalidResponse
	}
	body, err := readXMLBody(reader, descriptionOperation)
	if err != nil {
		return resolvedDescription{}, err
	}
	doc, err := decodeDescription(body)
	if err != nil {
		return resolvedDescription{}, err
	}
	if len(doc.services) == 0 && doc.rejected == (serviceRejections{}) {
		return resolvedDescription{}, nil
	}
	base, decision := doc.controlBase(fallback, route.gateway)
	result := resolvedDescription{
		base: decision, rejected: doc.rejected,
		services: make([]serviceCandidate, 0, min(maxServices, len(doc.services))),
	}
	for _, declaration := range doc.services {
		candidate, ok := declaration.resolve(base, fallback, route)
		if !ok {
			result.rejected.record(declaration.kind)
			continue
		}
		// The XML byte budget bounds raw declarations. Only usable
		// endpoints consume the smaller budget for network work.
		if len(result.services) >= maxServices {
			return resolvedDescription{}, r.ErrInvalidResponse
		}
		result.services = append(result.services, candidate)
	}
	// Only a missing capability on this route should prevent empty-scan
	// cooldown. A working sibling still wins over a broken declaration.
	if result.rejected.affects(route.gateway) && !route.hasMatch(result.services) {
		return result, r.ErrInvalidResponse
	}
	return result, nil
}

func (d *deviceDescription) controlBase(location *url.URL, gateway netip.Addr) (*url.URL, baseDecision) {
	switch {
	case d.base.state == fieldMissing:
		return location, baseAbsent
	case d.base.state == fieldMalformed:
		return location, baseMalformed
	case d.base.value == "":
		return location, baseEmpty
	}
	if base, ok := parseControlURL(d.base.value, gateway); ok {
		return base, baseSelected
	}
	return location, baseRejected
}

func (s *serviceDeclaration) resolve(base, location *url.URL, route upnpRoute) (serviceCandidate, bool) {
	ref, err := url.Parse(s.control)
	if err != nil {
		return serviceCandidate{}, false
	}
	endpoint, ok := gatewayControlURL(base.ResolveReference(ref), route.gateway)
	if !ok {
		return serviceCandidate{}, false
	}
	candidate := serviceCandidate{
		Type: s.kind, URL: endpoint.String(), Gateway: route.gateway, Egress: route.egress,
	}
	if base == location || ref.IsAbs() || ref.Host != "" {
		return candidate, true
	}
	alternate, ok := gatewayControlURL(location.ResolveReference(ref), route.gateway)
	if ok && *alternate != *endpoint {
		candidate.locationURL = alternate.String()
	}
	return candidate, true
}
