package upnp

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const (
	soapNamespace        = "http://schemas.xmlsoap.org/soap/envelope/"
	soapNamespaceNoSlash = "http://schemas.xmlsoap.org/soap/envelope"
	upnpErrorNamespace   = "urn:schemas-upnp-org:control-1-0"
)

func decodeSOAPResponse(response *http.Response, action, service string) (map[string]string, error) {
	status := response.StatusCode
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: UPnP %s HTTP %d", errUnauthorized, action, status)
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return nil, fmt.Errorf("%w: UPnP %s HTTP %d", errControlUnsupported, action, status)
	case http.StatusOK, http.StatusInternalServerError:
	default:
		return nil, fmt.Errorf("%w: UPnP %s HTTP %d", r.ErrUnavailable, action, status)
	}
	data, err := readSOAPBody(response.Body)
	if err != nil {
		return nil, err
	}
	// Deletion actions return no output arguments; accept an empty HTTP 200
	// body as best-effort completion. Creation and renewal actions still
	// require a SOAP response element so an empty HTTP 200 stays unconfirmed
	// for ownership readback and bounded renewal backoff.
	if status == http.StatusOK && len(bytes.TrimSpace(data)) == 0 && allowsEmptySOAPSuccess(action) {
		return map[string]string{}, nil
	}
	message, err := parseSOAPResponse(data, action)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK && message.payload.Local == action+"Response" && matchesServiceNamespace(message.payload, service) {
		return message.fields, nil
	}
	if message.payload.Local != "Fault" {
		return nil, r.ErrInvalidResponse
	}
	raw := strings.TrimSpace(message.fields["errorCode"])
	code, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || len(raw) != 3 || code < 400 {
		return nil, r.ErrInvalidResponse
	}
	fault := &SOAPFault{Action: action, StatusCode: status, Code: uint16(code)}
	// Some IGDs report missing entries with HTTP 200. Accept only explicit
	// absence so an ambiguous creation reply cannot authorize another write.
	if status == http.StatusOK && !fault.reportsMissingEntry() {
		return nil, r.ErrInvalidResponse
	}
	return nil, fault
}

func allowsEmptySOAPSuccess(action string) bool {
	return action == "DeletePortMapping" || action == "DeletePinhole"
}

// Some IGDs omit namespaces. An explicit conflicting namespace or a second
// payload makes a response ambiguous and must never authorize another write.
func matchesNamespace(name xml.Name, want string) bool {
	return name.Space == "" || name.Space == want
}

// Some IGDs omit the trailing slash on the SOAP 1.1 envelope namespace.
func matchesSOAPNamespace(name xml.Name) bool {
	return name.Space == "" || name.Space == soapNamespace || name.Space == soapNamespaceNoSlash
}

// IGDs often reuse one IPv4 port-mapping response template across sibling WAN
// connection services (WANIPConnection:1/:2 and WANPPPConnection:1). Keep
// cross-family (e.g. IPv6 firewall) and unrelated namespaces rejected so
// unrelated XML cannot be mistaken for an action reply.
func matchesServiceNamespace(name xml.Name, want string) bool {
	if matchesNamespace(name, want) {
		return true
	}
	return isIPv4MappingService(want) && isIPv4MappingService(name.Space)
}

// Known output arguments consumed by WindShare for each UPnP action. Unknown
// vendor elements and their nested subtrees inside <action>Response are ignored
// for forward compatibility, while known fields remain strictly unique flat
// leaves so ambiguous gateway responses are still rejected.
func isKnownResponseField(action, key string) bool {
	switch action {
	case "GetExternalIPAddress":
		return key == "NewExternalIPAddress"
	case "GetFirewallStatus":
		return key == "FirewallEnabled" || key == "InboundPinholeAllowed"
	case "AddAnyPortMapping":
		return key == "NewReservedPort"
	case "GetSpecificPortMappingEntry":
		switch key {
		case "NewInternalClient", "NewInternalPort", "NewEnabled", "NewPortMappingDescription", "NewLeaseDuration":
			return true
		}
	case "AddPinhole":
		return key == "UniqueID"
	}
	return false
}

type soapMessage struct {
	envelope, body bool
	payload        xml.Name
	fields         map[string]string
	action         string
	filterFields   bool
}

func readSOAPBody(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	return data, nil
}

func readSOAP(reader io.Reader) (soapMessage, error) {
	data, err := readSOAPBody(reader)
	if err != nil {
		return soapMessage{}, err
	}
	return parseSOAP(data)
}

func parseSOAP(data []byte) (soapMessage, error) {
	return parseSOAPMessage(data, soapMessage{fields: make(map[string]string)})
}

func parseSOAPResponse(data []byte, action string) (soapMessage, error) {
	return parseSOAPMessage(data, soapMessage{
		fields:       make(map[string]string),
		action:       action,
		filterFields: true,
	})
}

func parseSOAPMessage(data []byte, m soapMessage) (soapMessage, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var path []xml.Name
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) && len(path) == 0 && m.payload.Local != "" {
			return m, nil
		}
		if err != nil {
			return soapMessage{}, r.ErrInvalidResponse
		}
		switch v := token.(type) {
		case xml.StartElement:
			path = append(path, v.Name)
			if len(path) > maxXMLDepth || !m.accept(path) {
				return soapMessage{}, r.ErrInvalidResponse
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		case xml.CharData:
			m.text(path, string(v))
		case xml.Directive:
			return soapMessage{}, r.ErrInvalidResponse
		}
	}
}

func (m *soapMessage) accept(path []xml.Name) bool {
	name := path[len(path)-1]
	switch len(path) {
	case 1:
		if m.envelope || name.Local != "Envelope" || !matchesSOAPNamespace(name) {
			return false
		}
		m.envelope = true
		return true
	case 2:
		if m.body || !matchesSOAPNamespace(name) {
			return false
		}
		m.body = name.Local == "Body"
		return m.body || name.Local == "Header"
	}
	if path[1].Local != "Body" {
		return true
	}
	if len(path) == 3 {
		if m.payload.Local != "" {
			return false
		}
		m.payload = name
		return name.Local != "Fault" || matchesSOAPNamespace(name)
	}
	if name.Local == "errorCode" {
		if len(path) != 6 || m.payload.Local != "Fault" || path[3].Local != "detail" ||
			path[4].Local != "UPnPError" || !matchesNamespace(path[4], upnpErrorNamespace) || !matchesNamespace(name, upnpErrorNamespace) {
			return false
		}
		return m.addField(name.Local)
	}
	if m.payload.Local == "Fault" {
		return path[len(path)-2].Local != "errorCode"
	}
	if !m.filterFields {
		return len(path) == 4 && m.addField(name.Local)
	}
	if len(path) == 4 {
		if !isKnownResponseField(m.action, name.Local) {
			return true
		}
		return m.addField(name.Local)
	}
	// Reject nested child elements inside a known output field so malformed
	// structured values cannot silently degrade to empty or partial text.
	// Unknown depth-4 elements and their subtrees are ignored (still bounded
	// by maxXMLDepth and the errorCode check above).
	return !isKnownResponseField(m.action, path[3].Local)
}

func (m *soapMessage) addField(key string) bool {
	if _, exists := m.fields[key]; exists {
		return false
	}
	m.fields[key] = ""
	return true
}

func (m *soapMessage) text(path []xml.Name, value string) {
	if len(path) < 4 || path[1].Local != "Body" {
		return
	}
	name := path[len(path)-1].Local
	if m.payload.Local == "Fault" {
		if name == "errorCode" {
			m.fields[name] += strings.TrimSpace(value)
		}
		return
	}
	if len(path) != 4 || (m.filterFields && !isKnownResponseField(m.action, name)) {
		return
	}
	m.fields[name] += strings.TrimSpace(value)
}
