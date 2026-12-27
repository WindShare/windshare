package nativepeer

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
)

func TestSelectedSocketRequiresCurrentAdmittedPair(t *testing.T) {
	for _, tc := range []struct {
		name           string
		admitted, keep bool
	}{
		{"STUN base", true, true},
		{"passive TCP", true, true},
		{"wrong port", true, false},
		{"pair switched", true, false},
		{"still negotiating", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			n := h.native
			state := &h.monitor.state
			backup := netip.MustParseAddr("10.8.0.2")
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: backup})
			state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1}}
			req := request(1)
			h.startProvider(t, req)
			cfg := h.requests[0]
			udp, tcp := cfg.SocketLease.PrimaryEndpoints()
			if len(udp) != 2 || len(tcp) != 2 || udp[1].Addr() != backup {
				t.Fatal(udp, tcp)
			}
			observe := func(protocol string, local, base netip.AddrPort) {
				cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
					Protocol: protocol, LocalAddress: local.Addr().String(), LocalPort: local.Port(), LocalBase: base,
				}})
			}
			observe("udp", udp[0], netip.AddrPort{})
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, tc.admitted)
			switch tc.name {
			case "STUN base":
				observe("udp", netip.MustParseAddrPort("203.0.113.1:5555"), udp[0])
			case "passive TCP":
				observe("tcp", tcp[0], netip.AddrPort{})
			case "wrong port":
				observe("udp", netip.AddrPortFrom(udp[0].Addr(), udp[0].Port()+1), netip.AddrPort{})
			case "pair switched":
				observe("udp", udp[1], netip.AddrPort{})
			}
			state.Addresses = state.Addresses[:1]
			n.Maintain(t.Context())
			if (cfg.SocketLease.ActiveClaim() != nil) != tc.keep {
				t.Fatal("selection from the wrong socket or admission was used")
			}
			if tc.keep {
				state.Addresses[0].AdapterID = "replacement"
				n.Maintain(t.Context())
				if !cfg.SocketLease.Retired() {
					t.Fatal("provider survived loss of its selected source")
				}
			}
		})
	}
}

func TestPruningBackupWithdrawsOnlyItsGatewayDemand(t *testing.T) {
	h := newHarness(t)
	n := h.native
	state := &h.monitor.state
	backup := netip.MustParseAddr("10.8.0.2")
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: backup})
	state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1}}
	router := &gateway.PCP{Server: netip.MustParseAddrPort("192.0.2.254:5351"), Egress: gateway.EgressID(1)}
	n.config.Reachability.SetGateways(1, []reachability.Gateway{&selectedGateway{Selector: router}})
	req := request(1)
	if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, req)
	cfg := h.requests[0]
	local := cfg.SocketLease.Endpoints()[0]
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "udp",
	}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	state.Addresses = state.Addresses[:1]
	n.Maintain(t.Context())
	n.mu.Lock()
	defer n.mu.Unlock()
	path := n.paths[pathKey{req.ProtocolSessionID, req.Binding.PeerPathID}]
	if !path.connected() || len(path.demandIDs) != 2 {
		t.Fatalf("expected only the surviving UDP/TCP demands: %v", path.demandIDs)
	}
	for endpoint := range path.demandIDs {
		if endpoint.Local.Addr() != local.Addr() {
			t.Fatal("stale demand", endpoint)
		}
	}
	if !slices.ContainsFunc(n.mappingFactsLocked(path), func(f reachability.Fact) bool {
		return f.Endpoint.Local == local && f.GatewayID != ""
	}) {
		t.Fatal("selected port mapping lost")
	}
}
