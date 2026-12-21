package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func firewallRoute() upnpRoute {
	return upnpRoute{generation: 1, egress: "7", gateway: netip.MustParseAddr("fe80::1%7"), local: netip.MustParseAddr("fe80::2%7")}
}

func TestIPv6SSDPBindsLocationAndControlToReplyLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		const location = "http://[fe80::1]:5000/root.xml"
		const router = "[fe80::1%7]:1900"
		socket := &ssdpFixture{target: netip.MustParseAddrPort("[ff02::c%7]:1900")}
		socket.replies = []ssdpReply{
			{},
			{"[fe80::1%12]:1900", location + "/wrong-link"},
			{"[fe80::1]:1900", location + "/unscoped"},
			{"[fe80::3%7]:1900", location + "/wrong-source"},
			{router, "http://[fe80::1%2512]/wrong-zone"},
			{router, "http://[2001:4860::1]/other"},
			{router, location},
		}
		var found []Service
		err := searchSSDP(t.Context(), socket, route, func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != location {
				t.Errorf("unexpected GET %s", req.URL)
			}
			return ssdpDescription(WANIPv6Firewall), nil
		}, func(services []Service) bool { found = services; return true })
		if err != nil || !slices.Equal(socket.searches, []string{"1", "2", "1", "2"}) || len(found) != 1 || found[0].Gateway != route.gateway || found[0].URL != "http://[fe80::1]:5000/ctl" {
			t.Fatal(err, found, socket.searches)
		}
		for _, bad := range []string{"http://[fe80::1%2512]/ctl", "http://[fe80::2]/ctl", "http://[2001:4860::1]/ctl"} {
			xml := "<root><service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>" + bad + "</controlURL></service></root>"
			if _, err := ParseDescription(strings.NewReader(xml), location, route.gateway, route.egress); err == nil {
				t.Fatal("accepted control URL", bad)
			}
		}
	})
}

func firewallAuto(route upnpRoute, do HTTPDo) *Auto {
	return &Auto{Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local, HTTP: do,
		discover: func(_ context.Context, key upnpRoute, publish func([]Service) bool) error {
			if key != route {
				return r.ErrInvalid
			}
			s := service(WANIPv6Firewall)
			if route.gateway.Is6() {
				s.URL = "http://[fe80::1]/ctl"
				s.Gateway = route.gateway
			}
			publish([]Service{s})
			return nil
		}}
}

func TestSharedFirewallUsesEachSocketAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		auto := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil })
		discover := auto.discover
		auto.discover = func(ctx context.Context, key upnpRoute, publish func([]Service) bool) error {
			scans.Add(1)
			return discover(ctx, key, publish)
		}
		for _, address := range []string{"[2001:4860::1]:4100", "[2001:4860::2]:4200"} {
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort(address)
			lease, err := auto.Create(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			s := lease.Token.(autoToken).service
			if auto.client(s).controlSource(req.Endpoint) != req.Endpoint.Local.Addr() {
				t.Fatal("endpoint inherited discovery source")
			}
			other := req
			other.Endpoint.Protocol = r.TCP
			if _, err = auto.Renew(t.Context(), other, lease); !errors.Is(err, r.ErrInvalid) {
				t.Fatal(err)
			}
			if err = auto.Delete(t.Context(), other, lease); !errors.Is(err, r.ErrInvalid) {
				t.Fatal(err)
			}
			if _, err = auto.Renew(t.Context(), req, lease); err != nil {
				t.Fatal(err)
			}
			if err = auto.Delete(t.Context(), req, lease); err != nil {
				t.Fatal(err)
			}
		}
		if scans.Load() != 1 {
			t.Fatal("per-address discovery", scans.Load())
		}
	})
}

func TestFirewallCompatibilityRequiresSafeFailure(t *testing.T) {
	for _, tc := range []struct {
		name          string
		compatibility bool
	}{
		{"absent", true}, {"denied", false}, {"prohibited", false}, {"policy", false}, {"text policy", false}, {"lost response", false}, {"missing handle", false}, {"accepted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var writes []string
				native := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
						switch tc.name {
						case "absent":
							return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
						case "text policy":
							return soapReply(req, "<FirewallEnabled>true</FirewallEnabled><InboundPinholeAllowed>false</InboundPinholeAllowed>"), nil
						case "policy":
							return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>"), nil
						}
					}
					if strings.Contains(req.Header.Get("SOAPAction"), "AddPinhole") {
						writes = append(writes, "v6")
						switch tc.name {
						case "denied":
							return soapFailure("606"), nil
						case "prohibited":
							return soapFailure("703"), nil
						case "lost response":
							return nil, io.ErrUnexpectedEOF
						case "missing handle":
							return soapReply(req, ""), nil
						}
					}
					return successfulMapping(req), nil
				})
				compat := firewallAuto(testUPnPRoute(), func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "AddPinhole") {
						writes = append(writes, "v4")
					}
					return successfulMapping(req), nil
				})
				a := r.New(r.Config{Gateways: []r.Gateway{compat, native}})
				defer a.Close(t.Context())
				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4400")
				if compat.client(service(WANIPv6Firewall)).controlSource(req.Endpoint) != compat.DiscoveryLocal {
					t.Fatal("wrong IPv4 control source")
				}
				if err := a.SetDemand(r.Demand{ID: "v6", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
				a.RefreshUnavailable()
				a.Reconcile(t.Context(), nil)
				want := []string{"v6"}
				if tc.compatibility {
					want = []string{"v4"}
				}
				if tc.name == "policy" || tc.name == "text policy" {
					want = nil
				}
				if !slices.Equal(writes, want) {
					t.Fatal(writes)
				}
			})
		})
	}
}
