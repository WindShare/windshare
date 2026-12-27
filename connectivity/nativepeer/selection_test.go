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

func startMappedSocket(t *testing.T, protocol string) (*harness, *selectedGateway, pionpeer.MappedEndpoint) {
	t.Helper()
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	t.Cleanup(func() { n.Close(t.Context()) })
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/24")
	router := netip.MustParseAddrPort("192.0.2.254:5351")
	state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4, Gateway: router.Addr()}}
	old := &selectedGateway{Selector: &gateway.PCP{Server: router, Egress: gateway.EgressID(1)}}
	n.config.Reachability.SetGateways(1, []reachability.Gateway{old})
	req := request(1)
	if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, req)
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	mappings := h.requests[0].CurrentMappings()
	index := slices.IndexFunc(mappings, func(m pionpeer.MappedEndpoint) bool { return m.Protocol == protocol })
	if index < 0 {
		t.Fatal("expected a translated socket", mappings)
	}
	return h, old, mappings[index]
}

func TestGatewayReplacementOnMappedSocket(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, remote    string
		useExternal, needsMapping bool
	}{
		{"local UDP", "udp", "192.0.2.3", false, false},
		{"local TCP", "tcp", "192.0.2.3", false, false},
		{"translated UDP", "udp", "192.0.2.3", true, true},
		{"translated TCP host", "tcp", "192.0.2.3", true, true},
		{"off-link host", "udp", "192.0.3.3", false, true},
		{"unresolved host", "udp", "peer.local", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, old, m := startMappedSocket(t, tc.protocol)
			n, state := h.native, &h.monitor.state
			req := request(1)
			cfg := h.requests[0]
			mappedCount := len(cfg.CurrentMappings())
			pair := pionpeer.PairFacts{
				Protocol: tc.protocol, LocalType: "host", LocalAddress: m.Local.Addr().String(), LocalPort: m.Local.Port(),
				RemoteType: "host", RemoteAddress: tc.remote, RemotePort: 5678,
			}
			if tc.useExternal {
				pair.LocalAddress, pair.LocalPort = m.External.Addr().String(), m.External.Port()
				if tc.protocol == "udp" {
					pair.LocalType, pair.LocalBase = "srflx", m.Local
				}
			}
			cfg.Observe(pionpeer.Event{Pair: &pair})
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
			owner := cfg.SocketLease.ActiveClaim()
			if owner == nil {
				t.Fatal("missing admitted owner")
			}
			if retained := len(n.config.Reachability.Facts()) != 0; retained != tc.needsMapping {
				t.Errorf("unexpected mapping retention before gateway change: %v", retained)
			}

			state.Routes[0].Gateway = netip.MustParseAddr("192.0.2.253")
			n.config.Reachability.SetGateways(2, nil)
			n.Maintain(t.Context())
			lostOwner := cfg.SocketLease.ActiveClaim() != owner
			if cfg.SocketLease.Retired() != tc.needsMapping || lostOwner != tc.needsMapping {
				t.Error("only a peer dependent on the disconnected gateway should lose its ICE owner")
			}
			if len(n.config.Reachability.Facts()) != 0 || int(old.deletes.Load()) != mappedCount {
				t.Error("disconnected router's mappings survived the transition")
			}
		})
	}
}

func TestSelectedMappingAcrossPrefixChange(t *testing.T) {
	h, router, m := startMappedSocket(t, "udp")
	n, cfg, req := h.native, h.requests[0], request(1)
	cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		Protocol: "udp", LocalBase: m.Local, LocalAddress: m.External.Addr().String(), LocalPort: m.External.Port(),
		RemoteAddress: "203.0.113.3", RemotePort: 5678,
	}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	owner := cfg.SocketLease.ActiveClaim()
	state := &h.monitor.state
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/23")
	n.Maintain(t.Context())
	if owner == nil || cfg.SocketLease.ActiveClaim() != owner || !slices.ContainsFunc(n.config.Reachability.Facts(), func(f reachability.Fact) bool {
		return f.Endpoint.Local == m.Local && f.External == m.External && f.GatewayID != ""
	}) {
		t.Fatal("the same mapping and forwarding hop should survive an unrelated prefix change")
	}
	state.Routes = nil
	n.config.Reachability.SetGateways(2, nil)
	n.Maintain(t.Context())
	if !cfg.SocketLease.Retired() || router.deletes.Load() == 0 || len(n.config.Reachability.Facts()) != 0 {
		t.Fatal("the pair or its mapping outlived the gateway")
	}
}

func TestSelectedPairSwitchDuringMappingGrace(t *testing.T) {
	h, old, m := startMappedSocket(t, "udp")
	n, cfg, req := h.native, h.requests[0], request(1)
	mappedCount := len(cfg.CurrentMappings())
	lan := pionpeer.PairFacts{
		Protocol: "udp", LocalAddress: m.Local.Addr().String(), LocalPort: m.Local.Port(),
		RemoteAddress: "192.0.2.3", RemotePort: 5678,
	}
	cfg.Observe(pionpeer.Event{Pair: &lan})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	if len(n.config.Reachability.Facts()) != 0 {
		t.Fatal("an unused translation remained published")
	}
	// ICE may select a candidate already signaled before LAN admission.
	h.now = h.now.Add(reachability.DefaultGrace / 2)
	cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		Protocol: "udp", LocalBase: m.Local, LocalAddress: m.External.Addr().String(), LocalPort: m.External.Port(),
		RemoteAddress: "203.0.113.3", RemotePort: 5678,
	}})
	h.now = h.now.Add(reachability.DefaultGrace)
	n.Maintain(t.Context())
	if facts := n.config.Reachability.Facts(); len(facts) != 1 || facts[0].Endpoint.Local != m.Local {
		t.Fatal("the newly selected translation expired during use", facts)
	}
	cfg.Observe(pionpeer.Event{Pair: &lan})
	h.now = h.now.Add(reachability.DefaultGrace)
	n.Maintain(t.Context())
	if len(n.config.Reachability.Facts()) != 0 || int(old.deletes.Load()) != mappedCount || cfg.SocketLease.Retired() {
		t.Fatal("the local pair inherited the previous translation")
	}
}

func TestSelectedNeighborRouteControlsGatewayDemand(t *testing.T) {
	h, _, m := startMappedSocket(t, "udp")
	n, cfg, req := h.native, h.requests[0], request(1)
	peer := pionpeer.PairFacts{
		Protocol: "udp", LocalAddress: m.Local.Addr().String(), LocalPort: m.Local.Port(),
		RemoteAddress: "192.0.2.3", RemotePort: 5678,
	}
	router := netip.MustParseAddr("192.0.2.254")
	n.pathLookup = func(networkstate.BoundPath) (int, netip.Addr, error) {
		return 1, router, nil
	}
	cfg.Observe(pionpeer.Event{Pair: &peer})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	if len(n.config.Reachability.Facts()) == 0 {
		t.Fatal("an in-prefix host route still needs its router lease")
	}
	router = netip.Addr{}
	cfg.Observe(pionpeer.Event{Pair: &peer})
	if len(n.config.Reachability.Facts()) != 0 {
		t.Fatal("an on-link selection retained the previous router lease")
	}
}

func TestInitialRouteLookupAcrossNetworkObservations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*networkstate.State, func())
		wantSamples int
		redirected  bool
	}{
		{"rank only", func(s *networkstate.State, settle func()) {
			s.Routes[0].Metric++
			settle()
		}, 1, false},
		{"unrelated new link", func(s *networkstate.State, settle func()) {
			s.Addresses = append(s.Addresses, networkstate.Address{
				IP: netip.MustParseAddr("172.23.0.1"), Class: networkstate.ClassVirtual, InterfaceIndex: 9,
			})
			settle()
		}, 2, false},
		{"intermediate route cannot release mapping", func(s *networkstate.State, settle func()) {
			s.Addresses = append(s.Addresses, networkstate.Address{
				IP: netip.MustParseAddr("10.8.0.2"), Class: networkstate.ClassVPN, InterfaceIndex: 3,
			})
			settle()
			s.Addresses = s.Addresses[:1]
			settle()
		}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, m := startMappedSocket(t, "udp")
			n, cfg, req := h.native, h.requests[0], request(1)
			state := &h.monitor.state
			settle := func() { n.Maintain(t.Context()) }
			calls := 0
			n.pathLookup = func(networkstate.BoundPath) (int, netip.Addr, error) {
				calls++
				if calls == 1 {
					tc.change(state, settle)
				} else if tc.redirected {
					return 1, state.Routes[0].Gateway, nil
				}
				return 1, netip.Addr{}, nil
			}
			cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
				Protocol: "udp", LocalAddress: m.Local.Addr().String(), LocalPort: m.Local.Port(),
				RemoteAddress: "192.0.2.3", RemotePort: 5678,
			}})
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
			retained := len(n.config.Reachability.Facts()) != 0
			if calls != tc.wantSamples || retained != tc.redirected {
				t.Fatalf("samples=%d, retained mapping=%v", calls, retained)
			}
			state.Addresses = append(state.Addresses, networkstate.Address{
				IP: netip.MustParseAddr("10.9.0.2"), Class: networkstate.ClassVPN, InterfaceIndex: 4,
			})
			settle()
			if cfg.SocketLease.Retired() != tc.redirected {
				t.Fatal("incorrect baseline for the next potential redirect")
			}
		})
	}
}

func TestDelayedRouteLookupCannotReplaceReselectedPair(t *testing.T) {
	h, _, m := startMappedSocket(t, "udp")
	n, cfg, req := h.native, h.requests[0], request(1)
	peer := pionpeer.PairFacts{
		Protocol: "udp", LocalAddress: m.Local.Addr().String(), LocalPort: m.Local.Port(),
		RemoteAddress: "192.0.2.3", RemotePort: 5678,
	}
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	var calls int
	n.pathLookup = func(networkstate.BoundPath) (int, netip.Addr, error) {
		calls++
		if calls == 1 {
			// Even the same socket and remote IP can acquire a new selection.
			cfg.Observe(pionpeer.Event{Pair: &peer})
			return 1, netip.Addr{}, nil
		}
		return 1, netip.MustParseAddr("192.0.2.254"), nil
	}
	cfg.Observe(pionpeer.Event{Pair: &peer})
	if calls != 2 || len(n.config.Reachability.Facts()) == 0 {
		t.Fatal("late on-link evidence released the new selection's mapping")
	}
}

func TestDelayedRouteRecheckCannotUndoNewerObservation(t *testing.T) {
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/24")
	original := netip.MustParseAddr("192.0.2.254")
	redirect := netip.MustParseAddr("192.0.2.253")
	state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4, Gateway: original}}
	var calls int
	n.pathLookup = func(networkstate.BoundPath) (int, netip.Addr, error) {
		calls++
		if calls == 2 {
			// A newer poll restores the old route before the redirect lookup
			// completes. Its generation must win even if no sockets changed.
			state.Routes[0].Gateway = original
			n.Maintain(t.Context())
			return 1, redirect, nil
		}
		return 1, netip.Addr{}, nil
	}
	req := request(1)
	h.startProvider(t, req)
	cfg := h.requests[0]
	local := cfg.SocketLease.Endpoints()[0]
	cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		Protocol: "udp", LocalAddress: local.Addr().String(), LocalPort: local.Port(),
		RemoteAddress: "192.0.2.3", RemotePort: 5678,
	}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	state.Routes[0].Gateway = redirect
	n.Maintain(t.Context())
	if calls != 2 || cfg.SocketLease.Retired() || n.NetworkGeneration() != 1 {
		t.Fatal("a superseded destination lookup retired the healthy LAN path")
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
