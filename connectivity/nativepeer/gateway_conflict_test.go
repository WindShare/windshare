package nativepeer

import (
	"context"
	"net/netip"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
)

type occupiedGateway struct {
	mappedGateway
	router netip.Addr
	calls  []reachability.Request
}

func (g *occupiedGateway) CreationRouter() netip.Addr { return g.router }

func (g *occupiedGateway) Applicable(req reachability.Request) bool {
	return req.Endpoint.Protocol == reachability.UDP && req.Endpoint.Local.Addr().Is4()
}

func (g *occupiedGateway) Create(ctx context.Context, req reachability.Request) reachability.LeaseResult {
	g.calls = append(g.calls, req)
	if len(g.calls) == 1 {
		lost := reachability.Lost(reachability.ErrLeaseLost)
		lost.DisputedPort = &reachability.PortConflict{ExternalPort: req.Endpoint.Local.Port()}
		return lost
	}
	return g.mappedGateway.Create(ctx, req)
}

func TestIPv4PortHistoryFollowsGatewayAcrossNetworkChange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*networkstate.State)
		excluded bool
	}{
		{"new IPv6 exit", func(s *networkstate.State) {
			s.Addresses = append(s.Addresses, networkstate.Address{InterfaceIndex: 2, IP: netip.MustParseAddr("2001:db8::1")})
			s.Routes = append(s.Routes, networkstate.Route{InterfaceIndex: 2, Family: 6, Gateway: netip.MustParseAddr("fe80::1%2")})
		}, true},
		{"same router address on another adapter", func(s *networkstate.State) { s.Addresses[0].AdapterID = "replacement" }, false},
		{"same interface with a new address", func(s *networkstate.State) { s.Addresses[0].IP = netip.MustParseAddr("192.0.2.55") }, false},
		{"resume", func(s *networkstate.State) { s.ResumeSequence++ }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			n := h.native
			defer n.Close(t.Context())
			g := &occupiedGateway{router: netip.MustParseAddr("192.0.2.254")}
			state := &h.monitor.state
			state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1, Gateway: g.router}}
			n.config.Reachability.SetGateways(1, []reachability.Gateway{g})
			start := func(session byte) {
				t.Helper()
				req := attemptFor(session)
				if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
					t.Fatal(err)
				}
				h.startProvider(t, req)
				n.Maintain(t.Context())
				h.now = h.now.Add(reachability.DefaultHeadStart)
				n.Maintain(t.Context())
			}
			start(1)
			tc.change(state)
			n.Maintain(t.Context())
			start(2)
			if len(g.calls) != 2 || g.calls[0].Endpoint.Generation == g.calls[1].Endpoint.Generation {
				t.Fatal("expected two allocations", g.calls)
			}
			port := g.calls[0].Endpoint.Local.Port()
			if g.calls[1].PortExcluded("", port) != tc.excluded {
				t.Fatal("wrong conflict scope", g.calls)
			}
		})
	}
}
