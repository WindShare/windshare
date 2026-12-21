package upnp

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

const maxXMLBytes = 64 * 1024
const maxXMLDepth = 16
const (
	soapInvalidAction                = 401
	soapActionFailed                 = 501
	soapOptionalActionNotImplemented = 602
	soapNotAuthorized                = 606
	soapNoPinhole                    = 704
	soapNoMapping                    = 714
	soapConflict                     = 718
	soapSamePortOnly                 = 724
	soapPermanentOnly                = 725
	soapExternalWildcardOnly         = 727
	soapNoPorts                      = 728
)

var errRequestNotSent = errors.New("UPnP request not sent")
var errUnauthorized = fmt.Errorf("%w: gateway authorization denied", r.ErrUnavailable)
var errControlUnsupported = fmt.Errorf("%w: gateway control endpoint unsupported", r.ErrUnavailable)

// SOAP codes belong to the action. A generic HTTP 500 without a valid fault
// cannot tell us whether a write was rejected or its reply was lost.
type SOAPFault struct {
	Action     string
	StatusCode int
	Code       uint16
}

func (f *SOAPFault) Error() string {
	return fmt.Sprintf("UPnP %s: HTTP %d SOAP %d", f.Action, f.StatusCode, f.Code)
}

func (f *SOAPFault) SOAPDetails() (action string, code uint16, status int) {
	return f.Action, f.Code, f.StatusCode
}

type writeOutcome uint8

const (
	writeUncertain writeOutcome = iota
	writeNotSent
	writeRejected
	writeAccepted
)

// Only pre-send failures, explicit SOAP faults, authorization denials, and
// unsupported control endpoints (HTTP 404/405/501) rule out side effects. A
// timeout or broken connection alone cannot tell us whether the write landed.
func classifyWrite(err error) writeOutcome {
	if err == nil {
		return writeAccepted
	}
	if errors.Is(err, errRequestNotSent) {
		return writeNotSent
	}
	if _, fault := errors.AsType[*SOAPFault](err); fault || errors.Is(err, errUnauthorized) || errors.Is(err, errControlUnsupported) {
		return writeRejected
	}
	return writeUncertain
}

func reportsMissingEntry(err error) bool {
	f, ok := errors.AsType[*SOAPFault](err)
	return ok && f.reportsMissingEntry()
}

func (f *SOAPFault) reportsMissingEntry() bool {
	return (f.Action == "GetSpecificPortMappingEntry" && f.Code == soapNoMapping) ||
		(f.Action == "UpdatePinhole" && f.Code == soapNoPinhole)
}

// A contradictory HTTP 200 fault can retire a lease, but cannot authorize
// a new write on this or another WAN service.
func confirmsMappingAbsent(err error) bool {
	return confirmsAbsence("GetSpecificPortMappingEntry", soapNoMapping, err)
}

func confirmsAbsence(action string, code uint16, err error) bool {
	f, ok := errors.AsType[*SOAPFault](err)
	return ok && f.StatusCode == http.StatusInternalServerError &&
		f.Action == action && f.Code == code
}

func (f *SOAPFault) Unwrap() error {
	if f.Code == soapNotAuthorized {
		return errUnauthorized
	}
	if f.reportsMissingEntry() {
		return r.ErrLeaseLost
	}
	return r.ErrUnavailable
}

type HTTPDo func(*http.Request) (*http.Response, error)

func validControlURL(raw string, gateway netip.Addr) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.User != nil || parsed.Fragment != "" {
		return false
	}
	host, err := netip.ParseAddr(parsed.Hostname())
	return err == nil && host.Unmap() == gateway.Unmap() && !host.IsUnspecified() && !host.IsMulticast()
}
func gatewayHTTP(local netip.Addr) (*http.Client, *http.Transport) {
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IP(local.AsSlice()), Zone: local.Zone()}, Timeout: 2 * time.Second}).DialContext, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client, transport
}
func (u *Client) call(ctx context.Context, request r.Request, action string, args map[string]string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errRequestNotSent, err)
	}
	if !validControlURL(u.Service.URL, u.Service.Gateway) || request.Endpoint.Egress != u.Service.Egress {
		return nil, fmt.Errorf("%w: %w", errRequestNotSent, r.ErrUnavailable)
	}
	var body bytes.Buffer
	body.WriteString("<?xml version=\"1.0\"?><s:Envelope xmlns:s=\"" + soapNamespace + "\" s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\"><s:Body><u:")
	body.WriteString(action)
	body.WriteString(" xmlns:u=\"")
	body.WriteString(u.Service.Type)
	body.WriteString("\">")
	keys := soapArgumentOrder(action)
	for _, key := range keys {
		body.WriteByte('<')
		body.WriteString(key)
		body.WriteByte('>')
		_ = xml.EscapeText(&body, []byte(args[key]))
		body.WriteString("</")
		body.WriteString(key)
		body.WriteByte('>')
	}
	body.WriteString("</u:")
	body.WriteString(action)
	body.WriteString("></s:Body></s:Envelope>")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Service.URL, &body)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRequestNotSent, err)
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", "\""+u.Service.Type+"#"+action+"\"")
	do := u.HTTP
	if do == nil {
		local := request.Endpoint.Local.Addr()
		if u.Service.ControlLocal.IsValid() {
			local = u.Service.ControlLocal
		}
		client, transport := gatewayHTTP(local)
		defer transport.CloseIdleConnections()
		do = client.Do
	}
	response, err := do(req)
	if err != nil {
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
			return nil, fmt.Errorf("%w: %w", errRequestNotSent, err)
		}
		return nil, err
	}
	defer response.Body.Close()
	return decodeSOAPResponse(response, action, u.Service.Type)
}

// SOAP argument order follows the UPnP service action schema; alphabetical
// maps work with permissive devices but fail on conforming ordered decoders.
func soapArgumentOrder(action string) []string {
	switch action {
	case "AddPortMapping", "AddAnyPortMapping":
		return []string{"NewRemoteHost", "NewExternalPort", "NewProtocol", "NewInternalPort", "NewInternalClient", "NewEnabled", "NewPortMappingDescription", "NewLeaseDuration"}
	case "GetSpecificPortMappingEntry", "DeletePortMapping":
		return []string{"NewRemoteHost", "NewExternalPort", "NewProtocol"}
	case "AddPinhole":
		return []string{"RemoteHost", "RemotePort", "InternalClient", "InternalPort", "Protocol", "LeaseTime"}
	case "UpdatePinhole":
		return []string{"UniqueID", "NewLeaseTime"}
	case "DeletePinhole":
		return []string{"UniqueID"}
	default:
		return nil
	}
}
