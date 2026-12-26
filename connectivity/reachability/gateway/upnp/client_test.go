package upnp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func request() r.Request {
	return r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("192.168.1.2:4000"), Protocol: r.UDP}, Lifetime: 120 * time.Second}
}

func soapEnvelope(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("<Envelope><Body>" + body + "</Body></Envelope>"))}
}
func soapSuccess(action, body string) *http.Response {
	return soapEnvelope("<" + action + "Response>" + body + "</" + action + "Response>")
}
func soapReply(req *http.Request, body string) *http.Response {
	_, action, _ := strings.Cut(req.Header.Get("SOAPAction"), "#")
	return soapSuccess(strings.TrimSuffix(action, "\""), body)
}
func service(kind string) Service {
	return Service{URL: "http://192.168.1.1/control", Type: kind, Gateway: netip.MustParseAddr("192.168.1.1"), Egress: "7"}
}
func ipv6Service(kind string) Service {
	return Service{URL: "http://[fe80::1]/control", Type: kind, Gateway: netip.MustParseAddr("fe80::1%7"), Egress: "7"}
}
func TestUPnPMappingLifecycle(t *testing.T) {
	for _, kind := range []string{WANIPv1, WANIPv2, WANPPP} {
		req := request()
		var actions []string
		client := &Client{Service: service(kind), HTTP: func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("SOAPAction")
			actions = append(actions, action)
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(action, "Add") && strings.Index(string(body), "<NewExternalPort>") > strings.Index(string(body), "<NewProtocol>") {
				t.Fatal("SOAP order")
			}
			switch {
			case strings.Contains(action, "GetExternalIPAddress"):
				return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
			case strings.Contains(action, "AddAnyPortMapping"):
				return soapReply(req, "<NewReservedPort>55000</NewReservedPort>"), nil
			case strings.Contains(action, "GetSpecificPortMappingEntry"):
				return soapReply(req, "<NewInternalClient>192.168.1.2</NewInternalClient><NewInternalPort>4000</NewInternalPort><NewEnabled>1</NewEnabled><NewLeaseDuration>60</NewLeaseDuration>"), nil
			default:
				return soapReply(req, ""), nil
			}
		}}
		leaseResult := client.Create(context.Background(), req)
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(kind, err)
		}
		port := uint16(4000)
		if kind == WANIPv2 {
			port = 55000
		}
		if lease.External.Port() != port || lease.Lifetime != time.Minute {
			t.Fatal(lease)
		}
		leaseResult = client.Renew(context.Background(), req, lease)
		lease, err = leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if err = client.Delete(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if len(actions) != 6 {
			t.Fatal(actions)
		}
	}
}
func TestUPnPPinholeWildcardRestrictedLifecycle(t *testing.T) {
	for _, remote := range []string{"", "[2001:4860::1]:5000"} {
		req := request()
		req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
		if remote != "" {
			req.Scope.Remote = netip.MustParseAddrPort(remote)
		}
		var actions []string
		client := &Client{Service: ipv6Service(WANIPv6Firewall), HTTP: func(httpReq *http.Request) (*http.Response, error) {
			action := httpReq.Header.Get("SOAPAction")
			actions = append(actions, action)
			if strings.Contains(action, "GetFirewallStatus") {
				return soapReply(httpReq, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>"), nil
			}
			if strings.Contains(action, "AddPinhole") {
				body, _ := io.ReadAll(httpReq.Body)
				if remote != "" && !strings.Contains(string(body), "<RemotePort>5000</RemotePort>") {
					t.Fatal("scope lost")
				}
				return soapReply(httpReq, "<UniqueID>77</UniqueID>"), nil
			}
			return soapReply(httpReq, ""), nil
		}}
		leaseResult := client.Create(context.Background(), req)
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if lease.External != req.Endpoint.Local || lease.ResourceID != "pinhole:77" {
			t.Fatal(lease)
		}
		leaseResult = client.Renew(context.Background(), req, lease)
		lease, err = leaseResult.Lease, leaseResult.Err
		if err != nil {
			t.Fatal(err)
		}
		if err = client.Delete(context.Background(), req, lease); err != nil {
			t.Fatal(err)
		}
		if len(actions) != 4 {
			t.Fatal(actions)
		}
	}
}
func TestUPnPPermanentAndMalformedRejected(t *testing.T) {
	req := request()
	deleted := false
	client := &Client{Service: service(WANIPv2), HTTP: func(req *http.Request) (*http.Response, error) {
		action := req.Header.Get("SOAPAction")
		switch {
		case strings.Contains(action, "GetExternalIPAddress"):
			return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
		case strings.Contains(action, "AddAnyPortMapping"):
			return soapReply(req, "<NewReservedPort>55000</NewReservedPort>"), nil
		case strings.Contains(action, "DeletePortMapping"):
			deleted = true
			return soapReply(req, ""), nil
		default:
			return installedMapping("0"), nil
		}
	}}
	if err := client.Create(context.Background(), req).Err; err == nil || !deleted {
		t.Fatal("permanent mapping accepted/leaked")
	}
	for _, response := range []string{"<NewExternalIPAddress>10.0.0.1</NewExternalIPAddress>", "<errorCode>606</errorCode>", "<bad>"} {
		client.HTTP = func(req *http.Request) (*http.Response, error) { return soapReply(req, response), nil }
		if err := client.Create(context.Background(), req).Err; err == nil {
			t.Fatal(response)
		}
	}
	client.Service.URL = "http://8.8.8.8/control"
	if err := client.Create(context.Background(), req).Err; err == nil {
		t.Fatal("untrusted control")
	}
	client.Service = ipv6Service(WANIPv6Firewall)
	if err := client.Create(context.Background(), req).Err; err == nil {
		t.Fatal("IPv4 pinhole")
	}
	req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	client.Service = ipv6Service(WANIPv6Firewall)
	if err := client.Create(context.Background(), req).Err; err == nil {
		t.Fatal("IPv4 gateway accepted IPv6 pinhole")
	}
	client.Service = ipv6Service(WANIPv6Firewall)
	client.HTTP = func(req *http.Request) (*http.Response, error) {
		return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>"), nil
	}
	if err := client.Create(context.Background(), req).Err; err == nil {
		t.Fatal("pinhole disallowed")
	}
	client.Service = service("unknown")
	if err := client.Create(context.Background(), request()).Err; err == nil {
		t.Fatal("unknown service")
	}
}
func TestXMLBoundsAndControlURLs(t *testing.T) {
	envelope := "<Envelope><Body><ActionResponse/></Body></Envelope>"
	deep := "<Envelope><Header>" + strings.Repeat("<a>", maxXMLDepth) + strings.Repeat("</a>", maxXMLDepth) + "</Header><Body><ActionResponse/></Body></Envelope>"
	validResp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(envelope))}
	if _, err := decodeSOAPResponse(validResp, "Action", WANIPv1); err != nil {
		t.Fatalf("rejected valid SOAP envelope: %v", err)
	}
	for _, body := range []string{strings.Repeat(" ", maxXMLBytes+1) + envelope, deep, "<Envelope>", "<!DOCTYPE foo>" + envelope} {
		resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
		if _, err := decodeSOAPResponse(resp, "Action", WANIPv1); err == nil {
			t.Fatal("accepted malformed/oversized XML")
		}
	}
	valid := []string{"http://192.168.1.1/control", "http://192.168.1.1:5000/a", "http://192.168.1.1:/a"}
	for _, raw := range valid {
		if !validControlURL(raw, netip.MustParseAddr("192.168.1.1")) {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{
		"https://192.168.1.1/a", "http://router/a", "http://user@192.168.1.1/a", "http://192.168.1.1/a#f", "http://8.8.8.8/",
		"http://192.168.1.1:0/a", "http://192.168.1.1:65536/a",
	} {
		if validControlURL(raw, netip.MustParseAddr("192.168.1.1")) {
			t.Fatal(raw)
		}
	}
	for _, protocol := range []r.Protocol{r.UDP, r.TCP} {
		req := request()
		req.Endpoint.Protocol = protocol
		if fmt.Sprint(mappingArgs(req, 55000)["NewExternalPort"]) != "55000" {
			t.Fatal("port")
		}
	}
}

func TestSOAPHTTPDoesNotFollowRedirectOrUseProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/redirect" {
			http.Redirect(w, req, "http://8.8.8.8/control", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte("<Envelope><Body><GetExternalIPAddressResponse><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></GetExternalIPAddressResponse></Body></Envelope>"))
	}))
	defer server.Close()
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("127.0.0.1:4000")
	u := &Client{Service: Service{URL: server.URL, Gateway: netip.MustParseAddr("127.0.0.1"), Egress: "7", Type: WANIPv1}}
	result, err := u.call(context.Background(), req, "GetExternalIPAddress", nil)
	if err != nil || result["NewExternalIPAddress"] != "8.8.8.8" {
		t.Fatal(result, err)
	}
	u.Service.URL = server.URL + "/redirect"
	if _, err = u.call(context.Background(), req, "GetExternalIPAddress", nil); err == nil {
		t.Fatal("redirect accepted")
	}
}
