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
			{source: "[fe80::1%12]:1900", location: location + "/wrong-link"},
			{source: "[fe80::1]:1900", location: location + "/unscoped"},
			{source: "[fe80::3%7]:1900", location: location + "/wrong-source"},
			{source: router, location: "http://[fe80::1%2512]/wrong-zone"},
			{source: router, location: "http://[2001:4860::1]/other"},
			{source: router, location: "http://[2001:4860::1]/other"},
			{source: router, location: location},
		}
		var found []serviceCandidate
		var events []r.Event
		err := searchSSDP(t.Context(), socket, route, func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != location {
				t.Errorf("unexpected GET %s", req.URL)
			}
			return ssdpDescription(WANIPv6Firewall), nil
		}, func(services []serviceCandidate) bool { found = services; return true }, func(e r.Event) { events = append(events, e) })
		if err != nil || !slices.Equal(socket.searches, []string{"1", "2", "1", "2"}) || len(found) != 1 || found[0].Gateway != route.gateway || found[0].URL != "http://[fe80::1]:5000/ctl" {
			t.Fatal(err, found, socket.searches)
		}
		wantRejected := []string{"http://[fe80::1%2512]/wrong-zone", "http://[2001:4860::1]/other"}
		if len(events) != len(wantRejected) {
			t.Fatalf("events = %+v, want %d rejected location traces", events, len(wantRejected))
		}
		wantEndpoint := r.Endpoint{Generation: route.generation, Egress: route.egress}
		for i, wantURL := range wantRejected {
			e := events[i]
			if e.Kind != "upnp-location-rejected" || e.Endpoint != wantEndpoint || e.GatewayID != route.gateway.String() ||
				!errors.Is(e.Error, r.ErrInvalidResponse) || !strings.Contains(e.Error.Error(), wantURL) {
				t.Fatalf("event[%d] = %+v, want upnp-location-rejected for %q", i, e, wantURL)
			}
		}
		for _, bad := range []string{"http://[fe80::1%2512]/ctl", "http://[fe80::2]/ctl", "http://[2001:4860::1]/ctl"} {
			xml := "<root><service><serviceType>" + WANIPv6Firewall + "</serviceType><controlURL>" + bad + "</controlURL></service></root>"
			if _, err := route.resolveDescription(strings.NewReader(xml), location); err == nil {
				t.Fatal("accepted control URL", bad)
			}
		}
	})
}

func firewallAuto(route upnpRoute, do HTTPDo) *Auto {
	return &Auto{Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local, HTTP: do,
		discover: func(_ context.Context, key upnpRoute, publish publishServices) error {
			if key != route {
				return r.ErrInvalid
			}
			s := ipv6Service(WANIPv6Firewall)
			s.URL = "http://[fe80::1]/ctl"
			s.Gateway = route.gateway
			publish.offer(s)
			return nil
		}}
}

func TestSharedFirewallUsesEachSocketAddressAndStrictFamily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var scans atomic.Int32
		auto := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) { return successfulMapping(req), nil })
		discover := auto.discover
		auto.discover = func(ctx context.Context, key upnpRoute, publish publishServices) error {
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
			if err := v4Auto.Create(t.Context(), req).Err; !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("IPv4 Auto Create(v6) = %v, want ErrUnavailable", err)
			}
			// Standalone Client without custom HTTP rejects cross-family local/gateway.
			crossClient := &Client{Service: service(WANIPv6Firewall)}
			if _, err := crossClient.call(t.Context(), req, "GetFirewallStatus", nil); !errors.Is(err, errRequestNotSent) || !errors.Is(err, r.ErrUnavailable) {
				t.Fatalf("cross-family Client.call = %v, want errRequestNotSent+ErrUnavailable", err)
			}
			leaseResult := auto.Create(t.Context(), req)
			lease, err := leaseResult.Lease, leaseResult.Err
			if err != nil {
				t.Fatal(err)
			}
			other := req
			other.Endpoint.Protocol = r.TCP
			if err = auto.Renew(t.Context(), other, lease).Err; !errors.Is(err, r.ErrInvalid) {
				t.Fatal(err)
			}
			if err = auto.Delete(t.Context(), other, lease); !errors.Is(err, r.ErrInvalid) {
				t.Fatal(err)
			}
			if err = auto.Renew(t.Context(), req, lease).Err; err != nil {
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

// The DHCP server is independent of the router with the unresolved write.
func (g *refreshablePCP) CreationRouter() netip.Addr {
	if g.ipv4 {
		return netip.MustParseAddr("192.168.1.9")
	}
	return netip.MustParseAddr("fe80::9%7")
}

func (g *refreshablePCP) Create(_ context.Context, req r.Request) r.LeaseResult {
	if !g.available.Load() {
		return r.Failed(r.ErrUnavailable)
	}
	if g.ipv4 {
		return r.Granted(r.Lease{External: netip.MustParseAddrPort("8.8.8.8:4000"), Lifetime: req.Lifetime, GatewayID: "dhcp-pcp-v4", ResourceID: "pcp:v4", Kind: "ipv4-mapping"})
	}
	return r.Granted(r.Lease{External: req.Endpoint.Local, Lifetime: req.Lifetime, GatewayID: "dhcp-pcp", ResourceID: "pcp:1", Kind: "ipv6-pinhole"})
}

func (g *refreshablePCP) Renew(ctx context.Context, req r.Request, _ r.Lease) r.LeaseResult {
	return g.Create(ctx, req)
}

func (g *refreshablePCP) Delete(context.Context, r.Request, r.Lease) error { return nil }

func TestNativeFirewallTerminalDecisionsAndDHCPPCPFallback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		terminal        bool
		wantWrites      int
		wantNoAuthErr   bool
		wantPolicyTrace string
		wantPolicyErr   error
	}{
		{"absent", false, 0, false, "", nil},
		{"firewall disabled", false, 0, true, "upnp-firewall-disabled", errFirewallDisabled},
		{"policy", false, 0, true, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
		{"text policy", false, 0, true, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
		{"disabled write", false, 1, true, "upnp-firewall-disabled", errFirewallDisabled},
		{"prohibited", false, 1, true, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
		{"denied", true, 1, false, "", nil},
		{"lost response", false, 1, false, "", nil},
		{"missing handle", false, 1, false, "", nil},
		{"accepted", false, 1, false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var writes []string
				var statusCalls atomic.Int32
				var observed []r.Event
				observe := func(e r.Event) { observed = append(observed, e) }
				native := firewallAuto(firewallRoute(), func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
						statusCalls.Add(1)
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
						case "disabled write":
							return soapFailure("702"), nil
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
				// Refresh while PCP is still unavailable must not replay unsafe or denied UPnP writes.
				a.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
				a.Reconcile(t.Context(), nil)
				if len(writes) != tc.wantWrites {
					t.Fatalf("writes = %v (len %d), want %d", writes, len(writes), tc.wantWrites)
				}
				if tc.wantNoAuthErr {
					for _, event := range observed {
						if errors.Is(event.Error, errUnauthorized) {
							t.Fatalf("misclassified policy/disabled status as unauthorized: %+v", event)
						}
					}
				}
				if tc.wantPolicyTrace != "" {
					if !slices.ContainsFunc(observed, func(e r.Event) bool { return e.Kind == tc.wantPolicyTrace }) {
						t.Fatalf("missing %s trace: %+v", tc.wantPolicyTrace, observed)
					}
					if slices.ContainsFunc(observed, func(e r.Event) bool { return e.Kind == "upnp-probe-rejected" }) {
						t.Fatalf("unexpected upnp-probe-rejected trace on policy stop: %+v", observed)
					}
					if statusCalls.Load() != 1 {
						t.Fatalf("GetFirewallStatus calls = %d, want 1 (cooldown should skip RefreshUnavailable)", statusCalls.Load())
					}
					if !slices.ContainsFunc(observed, func(e r.Event) bool {
						return e.Kind == "upnp-route-cooldown-skipped" &&
							errors.Is(e.Error, errRouteCooldown) &&
							errors.Is(e.Error, tc.wantPolicyErr)
					}) {
						t.Fatalf("missing upnp-route-cooldown-skipped with %v: %+v", tc.wantPolicyErr, observed)
					}
				}
				// Authority holds uncertain writes until expiry. Only a refusal
				// is terminal for the entire network generation.
				held := slices.ContainsFunc(observed, func(e r.Event) bool {
					return e.Kind == "lease-write-unconfirmed" && e.CreationHold == r.DefaultLeaseTTL && e.GatewayID == native.Gateway.String()
				})
				if held != (tc.name == "lost response" || tc.name == "missing handle") {
					t.Fatalf("unexpected write hold: %+v", observed)
				}
				gotSkipped := slices.ContainsFunc(observed, func(e r.Event) bool { return e.Kind == "upnp-terminal-skipped" })
				if gotSkipped != tc.terminal {
					t.Fatalf("upnp-terminal-skipped = %v, want %v (events: %+v)", gotSkipped, tc.terminal, observed)
				}
				// A late DHCP-discovered PCP server must still succeed on refresh even
				// after UPnP policy refusal or an unconfirmed UPnP write.
				if tc.name != "accepted" {
					pcp.available.Store(true)
					a.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
					a.Reconcile(t.Context(), nil)
					if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == "dhcp-pcp" }) {
						t.Fatalf("UPnP failure blocked DHCP PCP refresh: %+v", a.Facts())
					}
					if len(writes) != tc.wantWrites {
						t.Fatalf("refresh replayed UPnP writes: %v", writes)
					}
				}
			})
		})
	}
}

func TestFirewallPolicyStopsImmediatelyAndCoolsDownRoute(t *testing.T) {
	for _, tc := range []struct {
		name           string
		probeReply     string
		addPinholeCode string
		wantFaultCode  uint16
		wantTrace      string
		wantErr        error
	}{
		{"firewall disabled", "<FirewallEnabled>0</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>", "", 0, "upnp-firewall-disabled", errFirewallDisabled},
		{"firewall disabled by no", "<FirewallEnabled>no</FirewallEnabled><InboundPinholeAllowed>yes</InboundPinholeAllowed>", "", 0, "upnp-firewall-disabled", errFirewallDisabled},
		{"inbound prohibited", "<FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>0</InboundPinholeAllowed>", "", 0, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
		{"inbound prohibited by no", "<FirewallEnabled>yes</FirewallEnabled><InboundPinholeAllowed>No</InboundPinholeAllowed>", "", 0, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
		{"add pinhole firewall disabled", "", "702", soapFirewallDisabled, "upnp-firewall-disabled", errFirewallDisabled},
		{"add pinhole inbound prohibited", "", "703", soapInboundPinholeNotAllowed, "upnp-pinhole-prohibited", errInboundPinholeProhibited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := firewallRoute()
				wan1 := Service{URL: "http://[fe80::1]/wan1", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				wan2 := Service{URL: "http://[fe80::1]/wan2", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				var scans, wan1Probes, wan2Probes, wan1Writes atomic.Int32
				var allowPinhole atomic.Bool
				stopped := make(chan struct{})
				var stopOnce sync.Once
				var events []r.Event
				auto := &Auto{
					Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
					Observe: func(e r.Event) { events = append(events, e) },
					discover: func(ctx context.Context, _ upnpRoute, publish publishServices) error {
						scan := scans.Add(1)
						publish.offer(wan1, wan2)
						if scan == 1 {
							// Keep discovery open like a live ssdpWindow to verify immediate cancel.
							defer stopOnce.Do(func() { close(stopped) })
							<-ctx.Done()
							return ctx.Err()
						}
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						action := req.Header.Get("SOAPAction")
						if strings.Contains(action, "GetFirewallStatus") {
							if req.URL.String() == wan1.URL {
								wan1Probes.Add(1)
								if tc.probeReply != "" && !allowPinhole.Load() {
									return soapReply(req, tc.probeReply), nil
								}
							} else if req.URL.String() == wan2.URL {
								wan2Probes.Add(1)
							}
						}
						if strings.Contains(action, "AddPinhole") && req.URL.String() == wan1.URL {
							wan1Writes.Add(1)
							if tc.addPinholeCode != "" && !allowPinhole.Load() {
								return soapFailure(tc.addPinholeCode), nil
							}
						}
						return successfulMapping(req), nil
					},
				}

				req := request()
				req.Endpoint.Local = netip.MustParseAddrPort("[2001:4860::1]:4500")
				start := time.Now()
				err := auto.Create(t.Context(), req).Err
				<-stopped
				if !errors.Is(err, tc.wantErr) || !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("first Create err = %v, want %v", err, tc.wantErr)
				}
				if tc.wantFaultCode != 0 && !isSOAPFault(err, tc.wantFaultCode) {
					t.Fatalf("first Create err = %v, want SOAP fault %d", err, tc.wantFaultCode)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("policy stop waited %v instead of aborting immediately", elapsed)
				}
				if wan1Probes.Load() != 1 || wan2Probes.Load() != 0 {
					t.Fatalf("probes wan1=%d wan2=%d, want 1/0", wan1Probes.Load(), wan2Probes.Load())
				}
				if auto.cache.isTerminal(route, req) {
					t.Fatalf("policy stop marked route terminal instead of cooldown")
				}
				if !slices.ContainsFunc(events, func(e r.Event) bool {
					return e.Kind == tc.wantTrace && (tc.wantFaultCode == 0 || isSOAPFault(e.Error, tc.wantFaultCode))
				}) {
					t.Fatalf("missing %s trace: %+v", tc.wantTrace, events)
				}
				for _, forbidden := range []string{"upnp-probe-rejected", "upnp-install-fallback", "upnp-fallback-stopped"} {
					if slices.ContainsFunc(events, func(e r.Event) bool { return e.Kind == forbidden }) {
						t.Fatalf("unexpected %s trace: %+v", forbidden, events)
					}
				}

				// Within upnpServiceTTL, a sibling endpoint on the same route skips SSDP/SOAP in 0ms.
				tcpReq := req
				tcpReq.Endpoint.Protocol = r.TCP
				writesBeforeCooldown := wan1Writes.Load()
				start = time.Now()
				err = auto.Create(t.Context(), tcpReq).Err
				if !errors.Is(err, errRouteCooldown) || !errors.Is(err, tc.wantErr) || !errors.Is(err, r.ErrUnavailable) {
					t.Fatalf("cooldown Create err = %v, want errRouteCooldown+%v", err, tc.wantErr)
				}
				if tc.wantFaultCode != 0 && !isSOAPFault(err, tc.wantFaultCode) {
					t.Fatalf("cooldown Create err = %v, want SOAP fault %d", err, tc.wantFaultCode)
				}
				if elapsed := time.Since(start); elapsed != 0 || scans.Load() != 1 || wan1Probes.Load() != 1 || wan1Writes.Load() != writesBeforeCooldown {
					t.Fatalf("cooldown did not skip scan: elapsed=%v scans=%d probes=%d writes=%d", elapsed, scans.Load(), wan1Probes.Load(), wan1Writes.Load())
				}
				if !slices.ContainsFunc(events, func(e r.Event) bool {
					return e.Kind == "upnp-route-cooldown-skipped" && errors.Is(e.Error, tc.wantErr)
				}) {
					t.Fatalf("missing upnp-route-cooldown-skipped with %v: %+v", tc.wantErr, events)
				}

				// After upnpServiceTTL expires, the same route re-probes and can confirm a service.
				allowPinhole.Store(true)
				time.Sleep(upnpServiceTTL)
				leaseResult := auto.Create(t.Context(), req)
				lease, err := leaseResult.Lease, leaseResult.Err
				if err != nil || lease.Token.(autoToken).service.URL != wan1.URL || scans.Load() != 2 {
					t.Fatalf("post-TTL Create lease=%+v err=%v scans=%d", lease, err, scans.Load())
				}

				// If router policy flips back to disabled/prohibited on a warm cached service,
				// Create stops without rediscovery, clears the cached service, and enters cooldown.
				allowPinhole.Store(false)
				probesBeforeFlip := wan1Probes.Load()
				writesBeforeFlip := wan1Writes.Load()
				if err = auto.Create(t.Context(), req).Err; !errors.Is(err, tc.wantErr) {
					t.Fatalf("warm flip err = %v, want %v", err, tc.wantErr)
				}
				wantWritesAfterFlip := writesBeforeFlip
				if tc.addPinholeCode != "" {
					wantWritesAfterFlip++
				}
				if scans.Load() != 2 || wan1Probes.Load() != probesBeforeFlip+1 || wan1Writes.Load() != wantWritesAfterFlip {
					t.Fatalf("warm flip triggered rediscovery: scans=%d probes=%d writes=%d", scans.Load(), wan1Probes.Load(), wan1Writes.Load())
				}
				if err = auto.Create(t.Context(), tcpReq).Err; !errors.Is(err, errRouteCooldown) || !errors.Is(err, tc.wantErr) {
					t.Fatalf("post-flip cooldown err = %v, want errRouteCooldown+%v", err, tc.wantErr)
				}
				if scans.Load() != 2 || wan1Probes.Load() != probesBeforeFlip+1 || wan1Writes.Load() != wantWritesAfterFlip {
					t.Fatalf("post-flip cooldown did not skip SOAP: scans=%d probes=%d writes=%d", scans.Load(), wan1Probes.Load(), wan1Writes.Load())
				}

				// A network generation switch invalidates the cooldown immediately without waiting 60s.
				allowPinhole.Store(true)
				nextGen := req
				nextGen.Endpoint.Generation++
				leaseResult = auto.Create(t.Context(), nextGen)
				lease, err = leaseResult.Lease, leaseResult.Err
				if err != nil || lease.Token.(autoToken).service.URL != wan1.URL || scans.Load() != 3 {
					t.Fatalf("generation switch Create lease=%+v err=%v scans=%d", lease, err, scans.Load())
				}
			})
		})
	}
}

func TestIPv4ConflictVacancyCancelAllowsAuthorityRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var canceledOnce atomic.Bool
		var installed string
		probeEntered := make(chan struct{})
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
				publish.offer(service(WANIPv1))
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				action, args := readSOAPRequest(t, req)
				port := args["NewExternalPort"]
				switch action {
				case "AddPortMapping":
					if port == "4000" {
						return soapFailure("718"), nil
					}
					installed = port
					return successfulMapping(req), nil
				case "GetSpecificPortMappingEntry":
					if canceledOnce.CompareAndSwap(false, true) {
						close(probeEntered)
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					if port != installed {
						return soapFailure("714"), nil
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
		if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool {
			return f.GatewayID == route.gateway.String() && f.External.Port() != req.Endpoint.Local.Port()
		}) {
			t.Fatalf("canceled read-only vacancy probe permanently disabled UPnP: %+v", a.Facts())
		}
	})
}

func TestIPv4UPnPTerminalFailureStillAllowsDHCPPCPOnRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var upnpWrites atomic.Int32
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
				publish.offer(service(WANIPv1))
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
		a.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
		a.Reconcile(t.Context(), nil)
		if upnpWrites.Load() != 1 {
			t.Fatalf("UPnP writes = %d, want 1", upnpWrites.Load())
		}
		// Once DHCP discovers a PCP server, RefreshUnavailable must still establish a lease.
		pcp.available.Store(true)
		a.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
		a.Reconcile(t.Context(), nil)
		if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == "dhcp-pcp-v4" }) {
			t.Fatalf("IPv4 UPnP denial blocked DHCP PCP refresh: %+v", a.Facts())
		}
		if upnpWrites.Load() != 1 {
			t.Fatalf("UPnP writes after PCP refresh = %d, want 1", upnpWrites.Load())
		}
	})
}

func TestMultiWANProbeInterruptDoesNotPoisonSecondWAN(t *testing.T) {
	// Delay wan1 past headStart (500ms) so wan2 is already probing in parallel
	// before wan1's 606 arrives; interrupting wan2 must not poison wan2.
	for _, mode := range []string{"canceled", "deadline-exceeded"} {
		t.Run("authorization denied/"+mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := firewallRoute()
				wan1 := Service{URL: "http://[fe80::1]/wan1", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				wan2 := Service{URL: "http://[fe80::1]/wan2", Type: WANIPv6Firewall, Gateway: route.gateway, Egress: route.egress}
				var interruptedOnce atomic.Bool
				wan1Done := make(chan struct{})
				wan2Entered := make(chan struct{})
				var wan1Once sync.Once
				auto := &Auto{
					Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
					discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
						publish.offer(wan1, wan2)
						return nil
					},
					HTTP: func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == wan1.URL && strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
							if err := waitForGateway(req.Context(), 600*time.Millisecond); err != nil {
								return nil, err
							}
							wan1Once.Do(func() { close(wan1Done) })
							return soapFailure("606"), nil
						}
						if req.URL.String() == wan2.URL && strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
							if interruptedOnce.CompareAndSwap(false, true) {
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
				if mode == "canceled" {
					// Replace longer demand with a shorter surviving demand (< OperationTimeout
					// remaining) so Authority cancels wan2's read-only probe with context.Canceled.
					if err := a.SetDemand(r.Demand{ID: "short", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Second)}); err != nil {
						t.Fatal(err)
					}
					a.Withdraw("long")
					<-done
					// Extend surviving demand so the retry has enough budget for headStart + wan2.
					if err := a.SetDemand(r.Demand{ID: "short", Content: true, Endpoint: req.Endpoint, Until: time.Now().Add(time.Minute)}); err != nil {
						t.Fatal(err)
					}
				} else {
					// Let OperationTimeout expire naturally with context.DeadlineExceeded,
					// then verify RefreshUnavailable can still succeed via wan2.
					<-done
					a.RefreshUnavailable([]r.GatewayNetwork{req.Endpoint.GatewayNetwork()})
				}
				if auto.cache.isTerminal(route, req) {
					t.Fatalf("%s multi-WAN probe poisoned route terminal set", mode)
				}
				a.Reconcile(t.Context(), nil)
				if !slices.ContainsFunc(a.Facts(), func(f r.Fact) bool { return f.GatewayID == route.gateway.String() }) {
					t.Fatalf("wan2 was blocked after %s multi-WAN probe: %+v", mode, a.Facts())
				}
			})
		})
	}
}

func TestMultiWANProbeDenialWithInstallStopOperationDoesNotPoisonSecondWAN(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		wan1 := Service{URL: "http://192.168.1.1/wan1", Type: WANIPv1, Gateway: route.gateway, Egress: route.egress}
		wan2 := Service{URL: "http://192.168.1.1/wan2", Type: WANPPP, Gateway: route.gateway, Egress: route.egress}
		var timedOutOnce atomic.Bool
		wan1Denied := make(chan struct{})
		var wan1Once sync.Once
		auto := &Auto{
			Egress: route.egress, Gateway: route.gateway, DiscoveryLocal: route.local,
			discover: func(_ context.Context, _ upnpRoute, publish publishServices) error {
				publish.offer(wan1, wan2)
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				action, _ := readSOAPRequest(t, req)
				if req.URL.String() == wan1.URL && action == "GetExternalIPAddress" {
					// Delay past headStart so wan2 starts probing in parallel before 606 arrives.
					if err := waitForGateway(req.Context(), 600*time.Millisecond); err != nil {
						return nil, err
					}
					wan1Once.Do(func() { close(wan1Denied) })
					return soapFailure("606"), nil
				}
				if req.URL.String() == wan2.URL {
					switch action {
					case "GetExternalIPAddress":
						select {
						case <-wan1Denied:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
						return successfulMapping(req), nil
					case "AddPortMapping":
						if !timedOutOnce.Load() {
							return soapFailure("718"), nil
						}
					case "GetSpecificPortMappingEntry":
						if timedOutOnce.CompareAndSwap(false, true) {
							// Timeout during read-only vacancy probe yields stopOperation.
							<-req.Context().Done()
							return nil, req.Context().Err()
						}
					}
				}
				return successfulMapping(req), nil
			},
		}
		req := request()
		if err := auto.Create(t.Context(), req).Err; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first Create err = %v, want DeadlineExceeded", err)
		}
		if auto.cache.isTerminal(route, req) {
			t.Fatal("WAN1 606 + WAN2 stopOperation poisoned route terminal set")
		}
		leaseResult := auto.Create(t.Context(), req)
		lease, err := leaseResult.Lease, leaseResult.Err
		if err != nil || lease.Token.(autoToken).service.URL != wan2.URL {
			t.Fatalf("second Create lease=%+v err=%v, want wan2", lease, err)
		}
	})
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
	if set.len() != maxTerminalEntries {
		t.Fatalf("len = %d, want %d", set.len(), maxTerminalEntries)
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
}
