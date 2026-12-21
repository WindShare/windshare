package upnp

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestDescriptionBoundsAndTrust(t *testing.T) {
	raw := "<root><device><serviceList><service><serviceType>" + WANIPv2 + "</serviceType><controlURL>/ctl</controlURL></service><service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>pin</controlURL></service></serviceList></device></root>"
	gateway := netip.MustParseAddr("192.168.1.1")
	services, err := ParseDescription(strings.NewReader(raw), "http://192.168.1.1/root.xml", gateway, "7")
	if err != nil || len(services) != 2 || services[0].URL != "http://192.168.1.1/ctl" || services[1].URL != "http://192.168.1.1/pin" {
		t.Fatal(services, err)
	}
	for _, bad := range []string{
		strings.ReplaceAll(raw, "/ctl", "http://8.8.8.8/ctl"), strings.Repeat("<a>", maxXMLDepth+1),
		strings.Repeat("x", maxXMLBytes+1), "<root>", "<!DOCTYPE x><root/>",
		"<root>" + strings.Repeat("<service><serviceType>"+WANIPv1+"</serviceType><controlURL>/ctl</controlURL></service>", maxServices+1) + "</root>",
		"<root><service><service></service></service></root>",
	} {
		if _, err := ParseDescription(strings.NewReader(bad), "http://192.168.1.1/root.xml", gateway, "7"); err == nil {
			t.Fatal("accepted malformed description")
		}
	}
	if _, err := ParseDescription(strings.NewReader(raw), "http://8.8.8.8/root.xml", gateway, "7"); err == nil {
		t.Fatal("untrusted location")
	}
}

func TestAutomaticUPnPLifecycleAndValidation(t *testing.T) {
	auto := &Auto{Gateway: netip.MustParseAddr("192.168.1.1"), Egress: "7", ControlLocal: netip.MustParseAddr("192.168.1.2"),
		discover: func(_ context.Context, route upnpRoute, publish func([]Service) bool) error {
			if route.local.String() != "192.168.1.2" || route.egress != "7" {
				return errors.New("egress affinity")
			}
			publish([]Service{service("unknown"), service(WANIPv6Firewall)})
			return nil
		},
		HTTP: func(req *http.Request) (*http.Response, error) {
			action := req.Header.Get("SOAPAction")
			if strings.Contains(action, "GetFirewallStatus") {
				return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed>"), nil
			}
			if strings.Contains(action, "AddPinhole") {
				return soapReply(req, "<UniqueID>1</UniqueID>"), nil
			}
			return soapReply(req, ""), nil
		},
	}
	req := request()
	req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	leaseResult := auto.Create(context.Background(), req)
	lease, err := leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	leaseResult = auto.Renew(context.Background(), req, lease)
	lease, err = leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	if err = auto.Delete(context.Background(), req, lease); err != nil {
		t.Fatal(err)
	}
	if err = auto.Renew(context.Background(), req, r.Lease{}).Err; err == nil {
		t.Fatal("invalid token")
	}
	if err = auto.Delete(context.Background(), req, r.Lease{}); err == nil {
		t.Fatal("invalid delete token")
	}
	req.Endpoint.Generation++
	auto.discover = func(context.Context, upnpRoute, func([]Service) bool) error {
		return errors.New("discovery")
	}
	if err = auto.Create(context.Background(), req).Err; err == nil {
		t.Fatal("discovery failure")
	}
	auto.Egress = "other"
	if err = auto.Create(context.Background(), req).Err; err == nil {
		t.Fatal("egress")
	}
	if err = discoverUPnP(context.Background(), upnpRoute{local: netip.MustParseAddr("::1"), gateway: auto.Gateway}, nil); err == nil {
		t.Fatal("IPv6 SSDP")
	}
}
