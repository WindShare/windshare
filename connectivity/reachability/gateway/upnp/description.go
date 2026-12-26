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
			return parser.resolveServices()
		}
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		if err := parser.consume(token); err != nil {
			return nil, err
		}
	}
}

// The token state keeps the size/depth limits, optional UPnP 1.0 <URLBase>,
// and service boundaries under one owner; URL resolution happens once the
// complete document has been parsed so <URLBase> applies regardless of child
// order inside <root>.
type descriptionParser struct {
	base         *url.URL
	gateway      netip.Addr
	egress       string
	depth        int
	rootName     string
	hasURLBase   bool
	inURLBase    bool
	urlBase      string
	inService    bool
	serviceDepth int
	field        string
	service      Service
	services     []Service
}

func (p *descriptionParser) consume(token xml.Token) error {
	switch value := token.(type) {
	case xml.StartElement:
		return p.startElement(value.Name.Local)
	case xml.CharData:
		p.charData(string(value))
		return nil
	case xml.EndElement:
		return p.endElement()
	case xml.Directive:
		return r.ErrInvalidResponse
	default:
		return nil
	}
}

func (p *descriptionParser) startElement(name string) error {
	p.depth++
	if p.depth > maxXMLDepth || p.inURLBase {
		return r.ErrInvalidResponse
	}
	if p.depth == 1 {
		p.rootName = name
	}
	if p.depth == 2 && p.rootName == "root" && name == "URLBase" {
		if p.hasURLBase {
			return r.ErrInvalidResponse
		}
		p.hasURLBase = true
		p.inURLBase = true
		return nil
	}
	if name == "service" {
		if p.inService {
			return r.ErrInvalidResponse
		}
		p.inService = true
		p.serviceDepth = p.depth
		p.field = ""
		p.service = Service{Gateway: p.gateway, Egress: p.egress}
		return nil
	}
	if !p.inService {
		return nil
	}
	if p.depth == p.serviceDepth+1 {
		p.field = name
		return nil
	}
	if p.field == "serviceType" || p.field == "controlURL" {
		return r.ErrInvalidResponse
	}
	return nil
}

func (p *descriptionParser) charData(text string) {
	if p.inURLBase {
		p.urlBase += text
		return
	}
	if !p.inService || p.depth != p.serviceDepth+1 {
		return
	}
	switch p.field {
	case "serviceType":
		p.service.Type += text
	case "controlURL":
		p.service.URL += text
	}
}

func (p *descriptionParser) endElement() error {
	defer func() { p.depth-- }()
	switch {
	case p.inURLBase && p.depth == 2:
		p.inURLBase = false
		p.urlBase = strings.TrimSpace(p.urlBase)
	case p.inService && p.depth == p.serviceDepth:
		p.inService = false
		p.serviceDepth = 0
		p.field = ""
		return p.finishService()
	case p.inService && p.depth == p.serviceDepth+1:
		p.field = ""
	}
	return nil
}

func (p *descriptionParser) finishService() error {
	p.service.Type = strings.TrimSpace(p.service.Type)
	p.service.URL = strings.TrimSpace(p.service.URL)
	switch p.service.Type {
	case WANIPv1, WANIPv2, WANPPP, WANIPv6Firewall:
	default:
		return nil
	}
	if p.service.URL == "" {
		return r.ErrInvalidResponse
	}
	p.services = append(p.services, p.service)
	if len(p.services) > maxServices {
		return r.ErrInvalidResponse
	}
	return nil
}

func (p *descriptionParser) resolveServices() ([]Service, error) {
	effectiveBase := p.base
	if p.urlBase != "" {
		if !validControlURL(p.urlBase, p.gateway) {
			return nil, r.ErrInvalidResponse
		}
		parsedBase, err := url.Parse(p.urlBase)
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		effectiveBase = parsedBase
	}
	for i := range p.services {
		relative, err := url.Parse(p.services[i].URL)
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		resolved := effectiveBase.ResolveReference(relative).String()
		if !validControlURL(resolved, p.gateway) {
			return nil, r.ErrInvalidResponse
		}
		p.services[i].URL = resolved
	}
	return p.services, nil
}
