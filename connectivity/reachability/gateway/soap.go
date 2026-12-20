package gateway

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
	soapInvalidAction = 401
	soapNotAuthorized = 606
	soapNoPinhole     = 704
	soapNoMapping     = 714
	soapConflict      = 718
	soapPermanentOnly = 725
)

var errUnauthorized = fmt.Errorf("%w: gateway authorization denied", r.ErrUnavailable)

// SOAP codes belong to the action. HTTP status alone cannot tell us whether
// a write was rejected or its reply was lost.
type SOAPFault struct {
	Action     string
	StatusCode int
	Code       uint16
}

func (f *SOAPFault) Error() string {
	return fmt.Sprintf("UPnP %s: HTTP %d SOAP %d", f.Action, f.StatusCode, f.Code)
}

func isSOAPFault(err error, code uint16) bool {
	fault, ok := errors.AsType[*SOAPFault](err)
	return ok && fault.Code == code
}

func (f *SOAPFault) SOAPDetails() (action string, code uint16, status int) {
	return f.Action, f.Code, f.StatusCode
}

// Once a write succeeds, even an identical fault from verification or
// cleanup cannot authorize a second rule on another WAN connection.
func rejectedInstallation(err error) bool {
	f, ok := errors.AsType[*SOAPFault](err)
	if !ok || errors.Is(err, r.ErrLeaseLost) {
		return false
	}
	switch f.Action {
	case "AddPortMapping":
		return f.Code == soapInvalidAction || f.Code == soapConflict || f.Code == soapPermanentOnly
	case "AddAnyPortMapping", "AddPinhole":
		return f.Code == soapInvalidAction
	}
	return false
}

func (f *SOAPFault) Unwrap() error {
	if f.Code == soapNotAuthorized {
		return errUnauthorized
	}
	if (f.Action == "GetSpecificPortMappingEntry" && f.Code == soapNoMapping) ||
		(f.Action == "UpdatePinhole" && f.Code == soapNoPinhole) {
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
func (u *UPnP) call(ctx context.Context, request r.Request, action string, args map[string]string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validControlURL(u.Service.URL, u.Service.Gateway) || request.Endpoint.Egress != u.Service.Egress {
		return nil, r.ErrUnavailable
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
		return nil, err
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
		return nil, err
	}
	defer response.Body.Close()
	return decodeSOAPResponse(response, action, u.Service.Type)
}
