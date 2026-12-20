package gateway

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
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
)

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

func (f *SOAPFault) Unwrap() error {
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
	body.WriteString("<?xml version=\"1.0\"?><s:Envelope xmlns:s=\"http://schemas.xmlsoap.org/soap/envelope/\" s:encodingStyle=\"http://schemas.xmlsoap.org/soap/encoding/\"><s:Body><u:")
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
	result, err := xmlLeaves(response.Body)
	if err != nil {
		return nil, err
	}
	if raw := result["errorCode"]; raw != "" {
		code, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || len(raw) != 3 {
			return nil, r.ErrInvalidResponse
		}
		return nil, &SOAPFault{Action: action, StatusCode: response.StatusCode, Code: uint16(code)}
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: UPnP %s HTTP %d", r.ErrUnavailable, action, response.StatusCode)
	}
	return result, nil
}
func xmlLeaves(reader io.Reader) (map[string]string, error) {
	body, err := io.ReadAll(io.LimitReader(reader, maxXMLBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxXMLBytes {
		return nil, r.ErrInvalidResponse
	}
	decoder := xml.NewDecoder(bytes.NewReader(body))
	result := make(map[string]string)
	var stack []string
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, r.ErrInvalidResponse
		}
		switch value := token.(type) {
		case xml.StartElement:
			stack = append(stack, value.Name.Local)
			if len(stack) > maxXMLDepth {
				return nil, r.ErrInvalidResponse
			}
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, r.ErrInvalidResponse
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				text := strings.TrimSpace(string(value))
				if text != "" {
					result[stack[len(stack)-1]] += text
				}
			}
		case xml.Directive:
			return nil, r.ErrInvalidResponse
		}
	}
	if len(stack) != 0 {
		return nil, r.ErrInvalidResponse
	}
	return result, nil
}
