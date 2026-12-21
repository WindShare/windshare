package gateway

import (
	"context"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
)

func TestUnconfirmedPinholeAllowsImmediateIPv6PCP(t *testing.T) {
	now := time.Unix(500, 0)
	local := netip.MustParseAddrPort("[2606:4700::1]:4000")
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7}, {IP: local.Addr(), InterfaceIndex: 7}, {IP: netip.MustParseAddr("fe80::2%7"), InterfaceIndex: 7}},
		Routes:    []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")}, {InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")}},
	}, now)
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) { return DHCPOptions{}, nil }})
	defer discovery.Close()
	gateways := discovery.Gateways(snapshot, nil)
	auto := gateways[4].(*upnp.Auto)
	writes := 0
	// Replace only SSDP selection. The SOAP client and PCP codec exercise
	// the same failure classification as production.
	firewall := &upnp.Client{Service: upnp.Service{URL: "http://[fe80::1]/ctl", Type: upnp.WANIPv6Firewall, Egress: auto.Egress, Gateway: auto.Gateway},
		HTTP: func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
				body := "<Envelope><Body><GetFirewallStatusResponse><FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed></GetFirewallStatusResponse></Body></Envelope>"
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			writes++
			return nil, io.ErrUnexpectedEOF
		},
	}
	// A second IPv6 router remains independent of the unconfirmed pinhole.
	pcp := &PCP{Server: netip.MustParseAddrPort("[fe80::3%7]:5351"), Egress: auto.Egress}
	gateways = []r.Gateway{firewall, pcp}
	pcp.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, pkt []byte) ([]byte, error) {
		out := pcpResponse(pkt)
		ip := local.Addr().As16()
		copy(out[44:], ip[:])
		copy(out[42:44], pkt[40:42])
		return out, nil
	}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: gateways})
	defer a.Close(t.Context())
	d := r.Demand{ID: "path", Endpoint: r.Endpoint{Generation: snapshot.GenerationID(), Egress: "7", Local: local, Protocol: r.UDP}, Content: true, Until: now.Add(r.DefaultDemandTTL)}
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(r.DefaultHeadStart)
	for i := range gateways {
		if a.Reconcile(t.Context(), nil).FallbackPending != (i+1 < len(gateways)) {
			t.Fatalf("unexpected fallback at gateway %d", i)
		}
	}
	for _, fact := range a.Facts() {
		if fact.Kind == "ipv6-pinhole" && fact.GatewayID == pcp.Server.String() && writes == 1 {
			return
		}
	}
	t.Fatal("independent IPv6 PCP did not establish a pinhole", a.Facts(), writes)
}

type pcpRefresh struct {
	now              time.Time
	authority        *r.Authority
	fallback         *PCP
	demand           r.Demand
	servers          []string
	natCalls, writes int
}

// Release DHCP only after the default router has an unconfirmed UPnP write.
// The default and .8 reject PCP. Other addresses can establish a lease.
func startPCPRefresh(t *testing.T, options []byte, hold time.Duration) *pcpRefresh {
	t.Helper()
	p := &pcpRefresh{now: time.Unix(1000, 0)}
	observer := networkstate.Observer{}
	snapshot := discoverySnapshot(&observer, 0)
	ready := make(chan struct{})
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(ctx context.Context, _ networkstate.Address) (DHCPOptions, error) {
		select {
		case <-ctx.Done():
			return DHCPOptions{}, ctx.Err()
		case <-ready:
		}
		return DHCPOptions{V4: options}, nil
	}})
	t.Cleanup(discovery.Close)
	gateways := discovery.Gateways(snapshot, nil)
	fallback := gateways[0].(*discoveredPCP).fallback
	p.fallback = fallback
	fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, pkt []byte) ([]byte, error) {
		p.servers = append(p.servers, server.Addr().String())
		if server == fallback.Server || server.Addr().String() == "192.168.1.8" {
			return nil, r.ErrUnavailable
		}
		return pcpResponse(pkt), nil
	}
	gateways[1].(*NATPMP).Exchange = func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
		p.natCalls++
		return nil, r.ErrUnavailable
	}
	auto := gateways[2].(*upnp.Auto)
	gateways[2] = &upnp.Client{Service: upnp.Service{URL: "http://192.168.1.1/ctl", Type: upnp.WANIPv2, Egress: auto.Egress, Gateway: auto.Gateway},
		HTTP: func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
				body := "<Envelope><Body><GetExternalIPAddressResponse><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></GetExternalIPAddressResponse></Body></Envelope>"
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			p.writes++
			return nil, io.ErrUnexpectedEOF
		},
	}
	a := r.New(r.Config{Now: func() time.Time { return p.now }, Gateways: gateways, LeaseTTL: hold})
	p.authority = a
	t.Cleanup(func() { a.Close(context.Background()) })
	p.demand = r.Demand{ID: "path", Endpoint: request().Endpoint, Content: true, Until: p.now.Add(r.DefaultDemandTTL)}
	if err := a.SetDemand(p.demand); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	p.now = p.now.Add(r.DefaultHeadStart)
	for range gateways {
		a.Reconcile(t.Context(), nil)
	}
	a.RefreshUnavailable([]r.GatewayNetwork{p.demand.Endpoint.GatewayNetwork()})
	for range gateways {
		a.Reconcile(t.Context(), nil)
	}
	if len(p.servers) != 1 || p.natCalls != 1 || p.writes != 1 {
		t.Fatal("replayed a conflicting router", p.servers, p.natCalls, p.writes)
	}
	close(ready)
	select {
	case <-discovery.Changes():
	case <-time.After(time.Second):
		t.Fatal("missing catalog refresh")
	}
	a.RefreshUnavailable([]r.GatewayNetwork{p.demand.Endpoint.GatewayNetwork()})
	return p
}

func (p *pcpRefresh) check(t *testing.T, leases int, servers ...string) {
	t.Helper()
	result := p.authority.Reconcile(t.Context(), nil)
	if result.FallbackPending || !slices.Equal(p.servers, servers) || p.natCalls != 1 || p.writes != 1 || len(p.authority.Facts()) != leases {
		t.Fatalf("PCP %v, NAT-PMP calls %d, UPnP writes %d, leases %v, fallback pending %v", p.servers, p.natCalls, p.writes, p.authority.Facts(), result.FallbackPending)
	}
}

func TestCatalogRefreshSkipsConflictingPCPServerGroup(t *testing.T) {
	const hold = 5 * time.Second
	p := startPCPRefresh(t, []byte{
		8, 192, 168, 1, 2, 192, 168, 1, 1,
		4, 192, 168, 1, 9,
	}, hold)
	p.check(t, 1, "192.168.1.1", "192.168.1.9")
	// Neither a catalog change nor expiry can displace the independent lease.
	p.authority.RefreshUnavailable([]r.GatewayNetwork{p.demand.Endpoint.GatewayNetwork()})
	p.now = p.now.Add(hold)
	p.check(t, 1, "192.168.1.1", "192.168.1.9", "192.168.1.9")
}

func TestPCPGrantRestoresRecoveryOnlyForItsRouterGroup(t *testing.T) {
	const hold = 5 * time.Second
	for _, tc := range []struct {
		name       string
		options    []byte
		wantWrites int
	}{
		{"alias", []byte{8, 192, 168, 1, 9, 192, 168, 1, 1}, 3},
		{"independent", []byte{4, 192, 168, 1, 9}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startPCPRefresh(t, tc.options, hold)
			p.now = p.now.Add(hold)
			p.check(t, 1, "192.168.1.1", "192.168.1.9")

			// The server withdraws the PCP grant and refuses new allocations.
			// Only an alias of the original router earned a fresh UPnP retry.
			p.fallback.Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, pkt []byte) ([]byte, error) {
				response := pcpResponse(pkt)
				clear(response[4:8])
				return response, nil
			}
			step := func() bool { return p.authority.Reconcile(t.Context(), nil).FallbackPending }
			p.now = p.now.Add(hold / 2)
			step()
			if len(p.authority.Facts()) != 0 {
				t.Fatal("lost PCP grant remained published")
			}
			if step() || p.natCalls != 2 {
				t.Fatal("expected quick PCP and NAT-PMP refusals to reach UPnP in the same pass")
			}
			if p.writes != 2 {
				t.Fatal("failed to fall back to UPnP after lease loss", p.writes)
			}
			p.now = p.now.Add(hold)
			step()
			if p.writes != tc.wantWrites {
				t.Fatalf("UPnP writes %d, want %d", p.writes, tc.wantWrites)
			}
		})
	}
}

func TestPCPResumesOnlyDeferredGroups(t *testing.T) {
	const shortHold = 5 * time.Second
	aliases := []byte{8, 192, 168, 1, 9, 192, 168, 1, 1}
	independent := []byte{4, 192, 168, 1, 8}
	for _, tc := range []struct {
		name    string
		options []byte
		hold    time.Duration
		before  []string
	}{
		{"only held aliases", aliases, shortHold, []string{"192.168.1.1"}},
		{"failed before held", slices.Concat(independent, aliases), shortHold, []string{"192.168.1.1", "192.168.1.8"}},
		{"failed after held", slices.Concat(aliases, independent), r.DefaultLeaseTTL, []string{"192.168.1.1", "192.168.1.8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startPCPRefresh(t, tc.options, tc.hold)
			expires := p.now.Add(tc.hold)
			for p.now.Before(expires) {
				p.check(t, 0, tc.before...)
				p.now = p.now.Add(min(r.DefaultDemandTTL/2, expires.Sub(p.now)))
				p.demand.Until = p.now.Add(r.DefaultDemandTTL)
				if err := p.authority.SetDemand(p.demand); err != nil {
					t.Fatal(err)
				}
			}
			p.check(t, 1, append(tc.before, "192.168.1.9")...)
		})
	}
	t.Run("withdrawn", func(t *testing.T) {
		p := startPCPRefresh(t, aliases, shortHold)
		p.check(t, 0, "192.168.1.1")
		p.authority.Withdraw(p.demand.ID)
		p.now = p.now.Add(shortHold)
		p.check(t, 0, "192.168.1.1")
	})
}
