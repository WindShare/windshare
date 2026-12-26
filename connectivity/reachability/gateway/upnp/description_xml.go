package upnp

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const deviceNamespace = "urn:schemas-upnp-org:device-1-0"

type fieldState uint8

const (
	fieldMissing fieldState = iota
	fieldPresent
	fieldMalformed
)

type descriptionField struct {
	state fieldState
	value string
}

type serviceFields struct {
	kind, control descriptionField
}

type descriptionParser struct {
	doc     deviceDescription
	service serviceFields
	text    strings.Builder
}

func decodeDescription(body []byte) (deviceDescription, error) {
	decoder := xml.NewDecoder(bytes.NewReader(body))
	var parser descriptionParser
	var path [maxXMLDepth + 1]string
	var depth int
	var seenRoot bool
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) && seenRoot && depth == 0 {
			return parser.doc, nil
		}
		if err != nil {
			return deviceDescription{}, r.ErrInvalidResponse
		}
		switch v := token.(type) {
		case xml.StartElement:
			if depth == maxXMLDepth || (depth == 0 && seenRoot) {
				return deviceDescription{}, r.ErrInvalidResponse
			}
			if depth == 0 {
				seenRoot = true
				if v.Name.Local == "root" && matchesNamespace(v.Name, deviceNamespace) {
					path[1] = "root"
				}
			} else {
				path[depth+1] = parser.child(path[depth], v.Name)
			}
			depth++
		case xml.CharData:
			if parser.field(path[depth]) != nil {
				parser.text.Write(v)
			} else if depth == 0 && len(bytes.TrimSpace(v)) != 0 {
				return deviceDescription{}, r.ErrInvalidResponse
			}
		case xml.EndElement:
			parser.finish(path[depth])
			depth--
		case xml.Directive:
			return deviceDescription{}, r.ErrInvalidResponse
		}
	}
}

// An empty scope propagates down an entire extension subtree. Keep consuming
// its tokens so that XML depth and directive limits still apply there.
func (p *descriptionParser) child(parent string, name xml.Name) string {
	if field := p.field(parent); field != nil {
		field.state = fieldMalformed
		return ""
	}
	if !matchesNamespace(name, deviceNamespace) {
		return ""
	}
	switch name.Local {
	case "URLBase":
		if parent == "root" {
			return name.Local
		}
	case "device":
		if parent == "root" || parent == "deviceList" {
			return name.Local
		}
	case "deviceList", "serviceList":
		if parent == "device" || parent == "root" {
			return name.Local
		}
	case "service":
		// Some descriptions omit the surrounding serviceList.
		if parent == "serviceList" || parent == "device" || parent == "root" {
			return name.Local
		}
		if parent == "service" {
			p.service.kind.state = fieldMalformed
		}
	case "serviceType", "controlURL":
		if parent == "service" {
			return name.Local
		}
	}
	return ""
}

func (p *descriptionParser) field(name string) *descriptionField {
	switch name {
	case "URLBase":
		return &p.doc.base
	case "serviceType":
		return &p.service.kind
	case "controlURL":
		return &p.service.control
	default:
		return nil
	}
}

func (p *descriptionParser) finish(name string) {
	if field := p.field(name); field != nil {
		value := strings.TrimSpace(p.text.String())
		p.text.Reset()
		if field.state != fieldMissing {
			// Neither duplicate nor structured values can select an endpoint.
			*field = descriptionField{state: fieldMalformed}
		} else {
			*field = descriptionField{state: fieldPresent, value: value}
		}
	}
	if name != "service" {
		return
	}
	service := p.service
	p.service = serviceFields{}
	// An unreadable type could hide either family. Count it without
	// reserving a discovery slot or retaining its control reference.
	switch {
	case service.kind.state != fieldPresent || service.kind.value == "":
		p.doc.rejected.unknown++
	case !supportedService(service.kind.value):
		return
	case service.control.state != fieldPresent || service.control.value == "":
		p.doc.rejected.record(service.kind.value)
	default:
		p.doc.services = append(p.doc.services, serviceDeclaration{kind: service.kind.value, control: service.control.value})
	}
}

func supportedService(kind string) bool {
	return isIPv4MappingService(kind) || kind == WANIPv6Firewall
}
