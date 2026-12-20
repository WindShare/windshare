package gateway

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
	soapNamespace      = "http://schemas.xmlsoap.org/soap/envelope/"
	upnpErrorNamespace = "urn:schemas-upnp-org:control-1-0"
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
	message, err := readSOAP(response.Body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK && message.payload.Local == action+"Response" && matchesNamespace(message.payload, service) {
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

// Some IGDs omit namespaces. An explicit conflicting namespace or a second
// payload makes a response ambiguous and must never authorize another write.
func matchesNamespace(name xml.Name, want string) bool {
	return name.Space == "" || name.Space == want
}

type soapMessage struct {
	envelope, body bool
	payload        xml.Name
	fields         map[string]string
}

func readSOAP(reader io.Reader) (soapMessage, error) {
	data, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return soapMessage{}, err
	}
	if len(data) > maxXMLBytes {
		return soapMessage{}, r.ErrInvalidResponse
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	m := soapMessage{fields: make(map[string]string)}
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
		if m.envelope || name.Local != "Envelope" || !matchesNamespace(name, soapNamespace) {
			return false
		}
		m.envelope = true
		return true
	case 2:
		if m.body || !matchesNamespace(name, soapNamespace) {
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
		return name.Local != "Fault" || matchesNamespace(name, soapNamespace)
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
	return len(path) == 4 && m.addField(name.Local)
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
	if m.payload.Local == "Fault" && name != "errorCode" {
		return
	}
	m.fields[name] += strings.TrimSpace(value)
}
