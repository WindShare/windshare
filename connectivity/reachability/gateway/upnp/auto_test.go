package upnp

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
	route := firewallRoute()
	auto := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
		discover: func(_ context.Context, got upnpRoute, publish func([]Service) bool) error {
			if got.local != route.local || got.gateway != route.gateway || got.egress != route.egress {
				return errors.New("egress affinity")
			}
			publish([]Service{ipv6Service("unknown"), ipv6Service(WANIPv6Firewall)})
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
	if err = discoverUPnP(context.Background(), upnpRoute{local: netip.MustParseAddr("::1"), gateway: auto.Gateway}, nil, nil); err == nil {
		t.Fatal("IPv6 SSDP")
	}
}

func TestAutoApplicableDiscoveryRouteContract(t *testing.T) {
	v6Req := request()
	v6Req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
	for _, tc := range []struct {
		name    string
		egress  string
		gateway netip.Addr
		local   netip.Addr
		want    bool
	}{
		{"valid ipv6 route", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2%7"), true},
		{"missing discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.Addr{}, false},
		{"non-link-local discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("2606:4700::2"), false},
		{"unscoped discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2"), false},
		{"mismatched discovery local zone", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("fe80::2%12"), false},
		{"non-link-local gateway", "7", netip.MustParseAddr("2606:4700::1"), netip.MustParseAddr("fe80::2%7"), false},
		{"unscoped gateway", "7", netip.MustParseAddr("fe80::1"), netip.MustParseAddr("fe80::2%7"), false},
		{"mismatched gateway zone", "7", netip.MustParseAddr("fe80::1%12"), netip.MustParseAddr("fe80::2%7"), false},
		{"ipv4-mapped discovery local", "7", netip.MustParseAddr("fe80::1%7"), netip.MustParseAddr("::ffff:192.168.1.2"), false},
		{"non-numeric egress", "eth0", netip.MustParseAddr("fe80::1%eth0"), netip.MustParseAddr("fe80::2%eth0"), false},
		{"zero egress", "0", netip.MustParseAddr("fe80::1%0"), netip.MustParseAddr("fe80::2%0"), false},
		{"negative egress", "-1", netip.MustParseAddr("fe80::1%-1"), netip.MustParseAddr("fe80::2%-1"), false},
		{"signed egress", "+7", netip.MustParseAddr("fe80::1%+7"), netip.MustParseAddr("fe80::2%+7"), false},
		{"leading-zero egress", "07", netip.MustParseAddr("fe80::1%07"), netip.MustParseAddr("fe80::2%07"), false},
	} {
		t.Run("ipv6/"+tc.name, func(t *testing.T) {
			req := v6Req
			req.Endpoint.Egress = tc.egress
			var discovers atomic.Int32
			auto := &Auto{
				Egress:         tc.egress,
				Gateway:        tc.gateway,
				DiscoveryLocal: tc.local,
				discover: func(context.Context, upnpRoute, func([]Service) bool) error {
					discovers.Add(1)
					return r.ErrUnavailable
				},
			}
			if got := auto.Applicable(req); got != tc.want {
				t.Fatalf("Applicable() = %v, want %v", got, tc.want)
			}
			if tc.want {
				return
			}
			if err := auto.Create(t.Context(), req).Err; !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("Create() = %v, want ErrUnavailable", err)
			}
			if discovers.Load() != 0 || len(auto.cache.entries) != 0 {
				t.Fatalf("inapplicable IPv6 Auto started discovery=%d or allocated cache=%d", discovers.Load(), len(auto.cache.entries))
			}
			if err := discoverUPnP(t.Context(), auto.routeFor(req), nil, nil); !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("discoverUPnP() = %v, want ErrUnavailable", err)
			}
		})
	}

	v4Req := request()
	for _, tc := range []struct {
		name  string
		local netip.Addr
		want  bool
	}{
		{"omitted discovery local", netip.Addr{}, true},
		{"valid ipv4 discovery local", netip.MustParseAddr("192.168.1.2"), true},
		{"ipv6 discovery local", netip.MustParseAddr("fe80::2%7"), false},
		{"ipv4-mapped discovery local", netip.MustParseAddr("::ffff:192.168.1.2"), false},
	} {
		t.Run("ipv4/"+tc.name, func(t *testing.T) {
			var discovers atomic.Int32
			auto := &Auto{
				Egress:         "7",
				Gateway:        netip.MustParseAddr("192.168.1.1"),
				DiscoveryLocal: tc.local,
				discover: func(context.Context, upnpRoute, func([]Service) bool) error {
					discovers.Add(1)
					return r.ErrUnavailable
				},
			}
			if got := auto.Applicable(v4Req); got != tc.want {
				t.Fatalf("Applicable() = %v, want %v", got, tc.want)
			}
			if !tc.want {
				if err := auto.Create(t.Context(), v4Req).Err; !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("Create() = %v, want ErrUnavailable", err)
				}
				if discovers.Load() != 0 || len(auto.cache.entries) != 0 {
					t.Fatalf("inapplicable IPv4 Auto started discovery=%d or allocated cache=%d", discovers.Load(), len(auto.cache.entries))
				}
				if err := discoverUPnP(t.Context(), auto.routeFor(v4Req), nil, nil); !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("discoverUPnP() = %v, want ErrUnavailable", err)
				}
			}
		})
	}

	// Authority skips misconfigured IPv6 Auto at planning time without emitting
	// misleading gateway-unavailable events or touching its cache.
	synctest.Test(t, func(t *testing.T) {
		var discovers atomic.Int32
		var events []r.Event
		auto := &Auto{
			Egress:  "7",
			Gateway: netip.MustParseAddr("fe80::1%7"),
			discover: func(context.Context, upnpRoute, func([]Service) bool) error {
				discovers.Add(1)
				return r.ErrUnavailable
			},
		}
		authority := r.New(r.Config{
			Gateways: []r.Gateway{auto},
			Observe:  func(e r.Event) { events = append(events, e) },
		})
		defer authority.Close(t.Context())
		if err := authority.SetDemand(r.Demand{
			ID:       "v6",
			Content:  true,
			Endpoint: v6Req.Endpoint,
			Until:    time.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		authority.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		authority.Reconcile(t.Context(), nil)
		authority.RefreshUnavailable([]r.GatewayNetwork{v6Req.Endpoint.GatewayNetwork()})
		authority.Reconcile(t.Context(), nil)
		if discovers.Load() != 0 || len(auto.cache.entries) != 0 || len(events) != 0 {
			t.Fatalf("misconfigured IPv6 Auto ran in Authority: discovers=%d cache=%d events=%+v", discovers.Load(), len(auto.cache.entries), events)
		}
	})
}
