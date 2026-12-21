package upnp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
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
			s := ipv6Service(WANIPv6Firewall)
			s.URL = "http://[fe80::1]/ctl"
			s.Gateway = route.gateway
			publish([]Service{s})
			return nil
		}}
}

func TestSharedFirewallUsesEachSocketAddressAndStrictFamily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		auto := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil })
		discover := auto.discover
		auto.discover = func(ctx context.Context, key upnpRoute, publish func([]Service) bool) error {
			scans.Add(1)
			return discover(ctx, key, publish)
		}
		v4Req := request()
		if auto.Applicable(v4Req) {
			t.Fatal("IPv6 Auto accepted IPv4 request")
		}
		v4Auto := &Auto{Egress: "7", Gateway: netip.MustParseAddr("192.168.1.1"), DiscoveryLocal: netip.MustParseAddr("192.168.1.2")}
		for _, address := range []string{"[2001:4860::1]:4100", "[2001:4860::2]:4200"} {
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort(address)
			if v4Auto.Applicable(req) {
				t.Fatalf("IPv4 Auto accepted IPv6 request %s", address)
			}
			if _, err := v4Auto.Create(t.Context(), req); !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("IPv4 Auto Create(v6) = %v, want ErrUnavailable", err)
			}
			// Standalone Client without custom HTTP rejects cross-family local/gateway.
			crossClient := &Client{Service: service(WANIPv6Firewall)}
			if _, err := crossClient.call(t.Context(), req, "GetFirewallStatus", nil); !errors.Is(err, errRequestNotSent) || !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("cross-family Client.call = %v, want errRequestNotSent+ErrUnavailable", err)
			}
			lease, err := auto.Create(t.Context(), req)
			if err != nil {
				t.Fatal(err)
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

type refreshablePCP struct {
	ipv4      bool
	available atomic.Bool
}

func (g *refreshablePCP) Applicable(req r.Request) bool {
	return req.Endpoint.Local.Addr().Is4() == g.ipv4
}

func (g *refreshablePCP) Create(_ context.Context, req r.Request) (r.Lease, error) {
	if !g.available.Load() {
		return r.Lease{}, r.ErrUnavailable
	}
	if g.ipv4 {
		return r.Lease{External: netip.MustParseAddrPort("8.8.8.8:4000"), Lifetime: req.Lifetime, GatewayID: "dhcp-pcp-v4", ResourceID: "pcp:v4", Kind: "ipv4-mapping"}, nil
	}
	return r.Lease{External: req.Endpoint.Local, Lifetime: req.Lifetime, GatewayID: "dhcp-pcp", ResourceID: "pcp:1", Kind: "ipv6-pinhole"}, nil
}

func (g *refreshablePCP) Renew(ctx context.Context, req r.Request, _ r.Lease) (r.Lease, error) {
	return g.Create(ctx, req)
}

func (g *refreshablePCP) Delete(context.Context, r.Request, r.Lease) error { return nil }

func TestNativeFirewallTerminalDecisionsAndDHCPPCPFallback(t *testing.T) {
	for _, tc := range []struct {
		name          string
		terminal      bool
		wantNoAuthErr bool
	}{
		{"absent", false, false},
		{"firewall disabled", false, true},
		{"denied", true, false},
		{"prohibited", true, false},
		{"policy", true, true},
		{"text policy", true, true},
		{"lost response", true, false},
		{"missing handle", true, false},
		{"accepted", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var writes []string
				var observed []r.Event
				observe := func(e r.Event) { observed = append(observed, e) }
				native := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
						switch tc.name {
						case "absent":
							return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
						case "firewall disabled":
							return soapReply(req, "<FirewallEnabled>0</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>"), nil
						case "text policy":
							return soapReply(req, "<FirewallEnabled>True</FirewallEnabled><InboundPinholeAllowed>False</InboundPinholeAllowed>"), nil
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
				native.Observe = observe
				pcp := &refreshablePCP{}
				a := r.New(r.Config{Gateways: []r.Gateway{pcp, native}, Observe: observe})
				defer a.Close(t.Context())
				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4400")
				if err := a.SetDemand(r.Demand{ID: "v6", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				a.Reconcile(t.Context(), nil)
				// Refresh while PCP is still unavailable must not replay unsafe UPnP writes.
				a.RefreshUnavailable()
				a.Reconcile(t.Context(), nil)
				var want []string
				switch tc.name {
				case "denied", "prohibited", "lost response", "missing handle", "accepted":
					want = []string{"v6"}
				}
				if !slices.Equal(writes, want) {
					t.Fatalf("writes = %v, want %v", writes, want)
				}
				if tc.wantNoAuthErr {
					for _, event := range observed {
						if errors.Is(event.Error, errUnauthorized) {
							t.Fatalf("misclassified policy/disabled status as unauthorized: %+v", event)
						}
					}
				}
				if tc.name == "firewall disabled" && !slices.ContainsFunc(observed, func(e r.Event) bool { return e.Kind == "upnp-firewall-disabled" }) {
					t.Fatalf("missing upnp-firewall-disabled trace: %+v", observed)
				}
				// A late DHCP-discovered PCP server must still succeed on refresh even
				// after UPnP policy refusal or an unconfirmed UPnP write.
				if tc.terminal {
					if !slices.ContainsFunc(observed, func(e r.Event) bool { return e.Kind == "upnp-terminal-skipped" }) {
						t.Fatalf("missing upnp-terminal-skipped trace on refresh: %+v", observed)
					}
					pcp.available.Store(true)
					a.RefreshUnavailable()
					a.Reconcile(t.Context(), nil)
					if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == "dhcp-pcp" }) {
						t.Fatalf("UPnP terminal decision blocked DHCP PCP refresh: %+v", a.Facts())
					}
					if !slices.Equal(writes, want) {
						t.Fatalf("refresh replayed UPnP writes: %v", writes)
					}
				}
			})
		})
	}
}

func TestMultiWANFirewallPolicyFallsBackToSecondWAN(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
	}{
		{"policy disabled on wan1", "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>"},
		{"firewall off on wan1", "<FirewallEnabled>0</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := firewallRoute()
				wan1 := Service{URL: "http://[fe80::1]/wan1", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				wan2 := Service{URL: "http://[fe80::1]/wan2", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				auto := &Auto{
					Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{wan1, wan2})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == wan1.URL && strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
							return soapReply(req, tc.reply), nil
						}
						return successfulMapping(req), nil
					},
				}
				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4500")
				lease, err := auto.Create(t.Context(), req)
				if err != nil || lease.Token.(autoToken).service.URL != wan2.URL {
					t.Fatalf("lease=%+v err=%v, want wan2", lease, err)
				}
			})
		})
	}
}

func TestIPv4ConflictVacancyCancelAllowsAuthorityRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var canceledOnce atomic.Bool
		probeEntered := make(chan struct{})
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
				publish([]Service{service(WANIPv1)})
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				switch action {
				case "AddPortMapping":
					if !canceledOnce.Load() {
						return soapFailure("718"), nil
					}
					return successfulMapping(req), nil
				case "GetSpecificPortMappingEntry":
					if canceledOnce.CompareAndSwap(false, true) {
						close(probeEntered)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return successfulMapping(req), nil
				default:
					return successfulMapping(req), nil
				}
			},
		}
		a := r.New(r.Config{Gateways: []r.Gateway{auto}})
		defer a.Close(t.Context())
		req := request()
		now := time.Now()
		if err := a.SetDemand(r.Demand{ID: "long", Content: true, Endpoint: req.Endpoint, Until: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		reconcileDone := make(chan struct{})
		go func() {
			defer close(reconcileDone)
			a.Reconcile(t.Context(), nil)
		}()
		<-probeEntered
		// Replace the longer demand with a shorter surviving demand to cancel the
		// in-flight read-only vacancy probe without dropping authority need.
		if err := a.SetDemand(r.Demand{ID: "short", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
		a.Withdraw("long")
		<-reconcileDone
		a.Reconcile(t.Context(), nil)
		if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == route.gateway.String() }) {
			t.Fatalf("canceled read-only vacancy probe permanently disabled UPnP: %+v", a.Facts())
		}
	})
}

func TestCompletedIPv6ScanWithoutFirewallSkipsDuplicateScans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		var scans atomic.Int32
		var events []string
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			Observe: func(e r.Event) { events = append(events, e.Kind) },
			discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
				scans.Add(1)
				publish([]Service{ipv6Service(WANIPv1)})
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil },
		}
		v6 := request()
		v6.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4600")
		if _, err := auto.Create(t.Context(), v6); !errors.Is(err, r.ErrUnavailable) {
			t.Fatalf("first v6 err = %v, want ErrUnavailable", err)
		}
		v6.Endpoint.Protocol = r.TCP
		if _, err := auto.Create(t.Context(), v6); !errors.Is(err, r.ErrUnavailable) {
			t.Fatalf("second v6 err = %v, want ErrUnavailable", err)
		}
		if scans.Load() != 1 {
			t.Fatalf("expected 1 completed scan, got %d", scans.Load())
		}
		if !slices.Contains(events, "upnp-firewall-absent-cached") {
			t.Fatalf("missing upnp-firewall-absent-cached trace: %v", events)
		}
	})
}

func TestIPv4UPnPTerminalFailureStillAllowsDHCPPCPOnRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var upnpWrites atomic.Int32
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
				publish([]Service{service(WANIPv1)})
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if action == "AddPortMapping" {
					upnpWrites.Add(1)
					return soapFailure("606"), nil
				}
				return successfulMapping(req), nil
			},
		}
		pcp := &refreshablePCP{ipv4: true}
		a := r.New(r.Config{Gateways: []r.Gateway{pcp, auto}})
		defer a.Close(t.Context())
		req := request()
		if err := a.SetDemand(r.Demand{ID: "v4", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		a.Reconcile(t.Context(), nil)
		time.Sleep(r.DefaultHeadStart)
		a.Reconcile(t.Context(), nil)
		// Refresh while PCP is still absent must not replay the denied UPnP write.
		a.RefreshUnavailable()
		a.Reconcile(t.Context(), nil)
		if upnpWrites.Load() != 1 {
			t.Fatalf("UPnP writes = %d, want 1", upnpWrites.Load())
		}
		// Once DHCP discovers a PCP server, RefreshUnavailable must still establish a lease.
		pcp.available.Store(true)
		a.RefreshUnavailable()
		a.Reconcile(t.Context(), nil)
		if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == "dhcp-pcp-v4" }) {
			t.Fatalf("IPv4 UPnP denial blocked DHCP PCP refresh: %+v", a.Facts())
		}
		if upnpWrites.Load() != 1 {
			t.Fatalf("UPnP writes after PCP refresh = %d, want 1", upnpWrites.Load())
		}
	})
}

func TestMultiWANPolicyCancelDoesNotPoisonSecondWAN(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wan1Delay time.Duration
		wan1Reply func(*http.Request) *http.Response
	}{
		{"inbound prohibited", 0, func(req *http.Request) *http.Response {
			return soapReply(req, "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>")
		}},
		// Delay wan1 past headStart (500ms) so wan2 is already probing in parallel
		// before wan1's 606 arrives; canceling the operation must not poison wan2.
		{"authorization denied", 600 * time.Millisecond, func(*http.Request) *http.Response { return soapFailure("606") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := firewallRoute()
				wan1 := Service{URL: "http://[fe80::1]/wan1", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				wan2 := Service{URL: "http://[fe80::1]/wan2", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				var canceledOnce atomic.Bool
				wan1Done := make(chan struct{})
				wan2Entered := make(chan struct{})
				var wan1Once sync.Once
				auto := &Auto{
					Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
						publish([]Service{wan1, wan2})
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == wan1.URL && strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
							if tc.wan1Delay > 0 {
								if err := waitForGateway(req.Context(), tc.wan1Delay); err != nil {
									return nil, err
								}
							}
							wan1Once.Do(func() { close(wan1Done) })
							return tc.wan1Reply(req), nil
						}
						if req.URL.String() == wan2.URL && strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
							if canceledOnce.CompareAndSwap(false, true) {
								close(wan2Entered)
								<-req.Context().Done()
								return nil, req.Context().Err()
							}
						}
						return successfulMapping(req), nil
					},
				}
				a := r.New(r.Config{Gateways: []r.Gateway{auto}})
				defer a.Close(t.Context())
				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4800")
				if err := a.SetDemand(r.Demand{ID: "long", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				done := make(chan struct{})
				go func() {
					defer close(done)
					a.Reconcile(t.Context(), nil)
				}()
				<-wan1Done
				<-wan2Entered
				synctest.Wait()
				// Replace longer demand with a shorter surviving demand (< OperationTimeout
				// remaining) so Authority cancels wan2's read-only probe with context.Canceled.
				if err := a.SetDemand(r.Demand{ID: "short", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Second)}); err != nil {
					t.Fatal(err)
				}
				a.Withdraw("long")
				<-done
				if auto.cache.isTerminal(route, req) {
					t.Fatal("canceled multi-WAN probe poisoned route terminal set")
				}
				// Extend surviving demand so the retry has enough budget for headStart + wan2.
				if err := a.SetDemand(r.Demand{ID: "short", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == route.gateway.String() }) {
					t.Fatalf("wan2 was blocked after canceled multi-WAN probe: %+v", a.Facts())
				}
			})
		})
	}
}

func TestTerminalSetEvictsOldestFIFO(t *testing.T) {
	var set terminalSet
	makeKey := func(gen uint64, port uint16) terminalKey {
		req := request()
		req.Endpoint.Generation = gen
		req.Endpoint.Local = netip.AddrPortFrom(netip.MustParseAddr("2001:4860::1"), port)
		return terminalKey{req.Endpoint, req.Scope}
	}
	const overflow = 5
	for i := range maxTerminalEntries + overflow {
		set.add(makeKey(1, uint16(1000+i)))
	}
	for i := range overflow {
		if set.has(makeKey(1, uint16(1000+i))) {
			t.Fatalf("oldest entry %d was not evicted", i)
		}
	}
	for i := overflow; i < maxTerminalEntries+overflow; i++ {
		if !set.has(makeKey(1, uint16(1000+i))) {
			t.Fatalf("recent active entry %d lost protection", i)
		}
	}
	set.clear()
	if set.len() != 0 || set.has(makeKey(1, uint16(1000+overflow))) {
		t.Fatal("clear did not reset terminalSet")
	}
}
