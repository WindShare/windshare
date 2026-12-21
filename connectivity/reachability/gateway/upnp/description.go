package upnp

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"strings"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const maxServices = 8

func ParseDescription(reader io.Reader, location string, gateway netip.Addr, egress string) ([]Service, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	base, err := url.Parse(location)
	if err != nil || !validControlURL(location, gateway) {
		return nil, r.ErrInvalidResponse
	}
	parser := descriptionParser{base: base, gateway: gateway, egress: egress}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return parser.services, nil
		}
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		if err := parser.consume(token); err != nil {
			return nil, err
		}
	}
}

// The token state keeps the size/depth limits and service boundaries under one
// owner; URL resolution happens only after a complete supported service.
type descriptionParser struct {
	base      *url.URL
	gateway   netip.Addr
	egress    string
	depth     int
	inService bool
	field     string
	service   Service
	services  []Service
}

func (p *descriptionParser) consume(token xml.Token) error {
	switch value := token.(type) {
	case xml.StartElement:
		p.depth++
		if p.depth > maxXMLDepth {
			return r.ErrInvalidResponse
		}
		p.field = value.Name.Local
		if p.field == "service" {
			if p.inService {
				return r.ErrInvalidResponse
			}
			p.inService = true
			p.service = Service{Gateway: p.gateway, Egress: p.egress}
		}
	case xml.CharData:
		if !p.inService {
			return nil
		}
		switch p.field {
		case "serviceType":
			p.service.Type += strings.TrimSpace(string(value))
		case "controlURL":
			p.service.URL += strings.TrimSpace(string(value))
		}
	case xml.EndElement:
		if value.Name.Local == "service" {
			p.inService = false
			if err := p.finishService(); err != nil {
				return err
			}
		}
		p.field = ""
		p.depth--
	case xml.Directive:
		return r.ErrInvalidResponse
	}
	return nil
}

func (p *descriptionParser) finishService() error {
	switch p.service.Type {
	case WANIPv1, WANIPv2, WANPPP, WANIPv6Firewall:
	default:
		return nil
	}
	relative, err := url.Parse(p.service.URL)
	if err != nil {
		return r.ErrInvalidResponse
	}
	p.service.URL = p.base.ResolveReference(relative).String()
	if !validControlURL(p.service.URL, p.gateway) {
		return r.ErrInvalidResponse
	}
	p.services = append(p.services, p.service)
	if len(p.services) > maxServices {
		return r.ErrInvalidResponse
	}
	return nil
}
