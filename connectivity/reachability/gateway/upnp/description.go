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
}

type serviceDeclaration struct {
	kind, control descriptionField
}

type resolvedDescription struct {
	services []Service
	base     baseDecision
	rejected int
}

type baseDecision uint8

const (
	baseAbsent baseDecision = iota
	baseSelected
	baseEmpty
	baseMalformed
	baseRejected
)

func ParseDescription(reader io.Reader, location string, gateway netip.Addr, egress string) ([]Service, error) {
	result, err := resolveDescription(reader, location, gateway, egress)
	if err != nil {
		return nil, err
	}
	return result.services, nil
}

func resolveDescription(reader io.Reader, location string, gateway netip.Addr, egress string) (resolvedDescription, error) {
	fallback, ok := parseControlURL(location, gateway)
	if !ok {
		return resolvedDescription{}, r.ErrInvalidResponse
	}
	body, err := readXMLBody(reader)
	if err != nil {
		return resolvedDescription{}, err
	}
	doc, err := decodeDescription(body)
	if err != nil || len(doc.services) == 0 {
		return resolvedDescription{}, err
	}
	base, decision := doc.controlBase(fallback, gateway)
	result := resolvedDescription{base: decision, services: make([]Service, 0, len(doc.services))}
	for _, declaration := range doc.services {
		endpoint, ok := declaration.endpoint(base, gateway)
		if !ok {
			result.rejected++
			continue
		}
		result.services = append(result.services, Service{
			Type: declaration.kind.value, URL: endpoint, Gateway: gateway, Egress: egress,
		})
	}
	// Only a clean absence of supported services permits the SSDP cooldown.
	// One broken WAN must not suppress a working sibling on the same IGD.
	if len(result.services) == 0 {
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

func (s *serviceDeclaration) endpoint(base *url.URL, gateway netip.Addr) (string, bool) {
	if s.kind.state != fieldPresent || s.control.state != fieldPresent || s.control.value == "" {
		return "", false
	}
	ref, err := url.Parse(s.control.value)
	if err != nil {
		return "", false
	}
	resolved := base.ResolveReference(ref).String()
	return resolved, validControlURL(resolved, gateway)
}
