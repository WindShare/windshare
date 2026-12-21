package gateway

import (
	"context"
	"io"
	"net/http"
	"net/netip"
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
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7}, {IP: local.Addr(), InterfaceIndex: 7}},
		Routes:    []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")}, {InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")}},
	}, now)
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) { return DHCPOptions{}, nil }})
	defer discovery.Close()
	gateways := discovery.Gateways(snapshot, nil)
	auto := gateways[2].(*upnp.Auto)
	writes := 0
	// Replace only SSDP selection. The SOAP client and PCP codec exercise
	// the same failure classification and candidate ordering as production.
	gateways[2] = &upnp.Client{Service: upnp.Service{URL: "http://192.168.1.1/ctl", Type: upnp.WANIPv6Firewall, Egress: auto.Egress, Gateway: auto.Gateway, ControlLocal: auto.ControlLocal},
		HTTP: func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPAction"), "GetFirewallStatus") {
				body := "<Envelope><Body><GetFirewallStatusResponse><FirewallEnabled>1</FirewallEnabled><InboundPinholeAllowed>1</InboundPinholeAllowed></GetFirewallStatusResponse></Body></Envelope>"
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			writes++
			return nil, io.ErrUnexpectedEOF
		},
	}
	pcp := gateways[3].(*discoveredPCP).fallback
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

func TestCatalogRefreshSkipsConflictingPCPServerGroup(t *testing.T) {
	now := time.Unix(1000, 0)
	observer := networkstate.Observer{}
	snapshot := discoverySnapshot(&observer, 0)
	ready := make(chan struct{})
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(ctx context.Context, _ networkstate.Address) (DHCPOptions, error) {
		select {
		case <-ctx.Done():
			return DHCPOptions{}, ctx.Err()
		case <-ready:
		}
		return DHCPOptions{V4: []byte{
			8, 192, 168, 1, 2, 192, 168, 1, 1,
			4, 192, 168, 1, 9,
		}}, nil
	}})
	defer discovery.Close()
	gateways := discovery.Gateways(snapshot, nil)
	var pcpServers []netip.Addr
	var natCalls int
	fallback := gateways[0].(*discoveredPCP).fallback
	fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, pkt []byte) ([]byte, error) {
		pcpServers = append(pcpServers, server.Addr())
		if server == fallback.Server {
			return nil, r.ErrUnavailable
		}
		return pcpResponse(pkt), nil
	}
	gateways[1].(*NATPMP).Exchange = func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
		natCalls++
		return nil, r.ErrUnavailable
	}
	auto := gateways[2].(*upnp.Auto)
	gateways[2] = &upnp.Client{Service: upnp.Service{URL: "http://192.168.1.1/ctl", Type: upnp.WANIPv2, Egress: auto.Egress, Gateway: auto.Gateway},
		HTTP: func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.Header.Get("SOAPAction"), "GetExternalIPAddress") {
				body := "<Envelope><Body><GetExternalIPAddressResponse><NewExternalIPAddress>8.8.8.8</NewExternalIPAddress></GetExternalIPAddressResponse></Body></Envelope>"
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
			return nil, io.ErrUnexpectedEOF
		},
	}
	a := r.New(r.Config{Now: func() time.Time { return now }, Gateways: gateways})
	defer a.Close(t.Context())
	d := r.Demand{ID: "path", Endpoint: request().Endpoint, Content: true, Until: now.Add(r.DefaultDemandTTL)}
	if err := a.SetDemand(d); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(r.DefaultHeadStart)
	for range gateways {
		a.Reconcile(t.Context(), nil)
	}
	a.RefreshUnavailable()
	for range gateways {
		a.Reconcile(t.Context(), nil)
	}
	if len(pcpServers) != 1 || natCalls != 1 {
		t.Fatal("replayed a conflicting router", pcpServers, natCalls)
	}
	close(ready)
	select {
	case <-discovery.Changes():
	case <-time.After(time.Second):
		t.Fatal("missing catalog refresh")
	}
	a.RefreshUnavailable()
	a.Reconcile(t.Context(), nil)
	if len(pcpServers) != 2 || pcpServers[1].String() != "192.168.1.9" || len(a.Facts()) != 1 {
		t.Fatal("new independent PCP server unavailable", pcpServers, a.Facts())
	}
}
