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
					RemoteAddress: "203.0.113.22", RemotePort: 5555,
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
				state.Routes = append(state.Routes, networkstate.Route{
					Family: 4, InterfaceIndex: 1, Gateway: netip.MustParseAddr("192.0.2.254"), Metric: 20,
				})
				n.Maintain(t.Context())
				if cfg.SocketLease.ActiveClaim() == nil {
					t.Fatal("adding an unused gateway moved the selected path")
				}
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

func TestDestinationContinuityBelongsToOneAdmittedOwner(t *testing.T) {
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/24")
	state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.254")}}
	// An old callback can name exactly the same port as a serialized retry.
	first := h.startProvider(t, request(1))
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	lan, wan := request(2), attemptFor(2)
	active := h.startProvider(t, lan)
	h.startProvider(t, wan)
	previous, a, b := h.requests[0], h.requests[1], h.requests[2]
	if !previous.SocketLease.SameAllocation(a.SocketLease) {
		t.Fatal("expected a warm retry")
	}
	selectPeer := func(cfg pionpeer.AttemptConfig, dst string) {
		local := cfg.SocketLease.Endpoints()[0]
		cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
			Protocol: "udp", LocalAddress: local.Addr().String(), LocalPort: local.Port(), RemoteAddress: dst, RemotePort: 5678,
		}})
	}
	selectPeer(a, "192.0.2.3")
	selectPeer(b, "203.0.113.3")
	n.SetAdmitted(lan.ProtocolSessionID, lan.Binding, true)
	n.SetAdmitted(wan.ProtocolSessionID, wan.Binding, true)
	selectPeer(previous, "203.0.113.3")
	owner := a.SocketLease.ActiveClaim()
	state.Routes[0].Gateway = netip.MustParseAddr("192.0.2.253")
	n.Maintain(t.Context())
	if owner == nil || a.SocketLease.ActiveClaim() != owner || !b.SocketLease.Retired() {
		t.Fatal("a default gateway change must recover only the off-link receiver")
	}
	if err := active.Close(); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, request(3))
	fresh := h.requests[3].SocketLease
	if fresh.SameAllocation(a.SocketLease) || fresh.GenerationID() != n.NetworkGeneration() {
		t.Fatal("a destination-specific exception escaped the original claim")
	}
}

func TestSelectedMappedPathRequiresOriginalGateway(t *testing.T) {
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	defer n.Close(t.Context())
	state.Routes = []networkstate.Route{
		{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.254"), Metric: 10},
		{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.252"), Metric: 30},
	}
	n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{&mappedGateway{}}})
	req := request(1)
	if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, req)
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	cfg := h.requests[0]
	cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "udp", RemoteAddress: "203.0.113.3", RemotePort: 5678,
	}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	if !slices.ContainsFunc(n.config.Reachability.Facts(), func(f reachability.Fact) bool { return f.GatewayID != "" }) {
		t.Fatal("selected mapping unavailable")
	}
	state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.253"), Metric: 20})
	n.Maintain(t.Context())
	if cfg.SocketLease.ActiveClaim() == nil {
		t.Fatal("adding another gateway revoked a healthy mapped pair")
	}
	// The destination still uses the same default. The mapping's owner
	// cannot be disambiguated once a previously eligible router disappears.
	state.Routes = slices.Delete(state.Routes, 1, 2)
	n.Maintain(t.Context())
	if !cfg.SocketLease.Retired() {
		t.Fatal("a stable destination overrode an unconfirmed gateway lease")
	}
}
