package nativepeer

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

type backupGateway struct {
	mappedGateway
	selector gateway.PCP
}

func (g *backupGateway) CreationRouter() netip.Addr { return g.selector.CreationRouter() }
func (g *backupGateway) Applicable(req reachability.Request) bool {
	return req.Endpoint.Protocol == reachability.UDP && g.selector.Applicable(req)
}

func (g *backupGateway) Delete(context.Context, reachability.Request, reachability.Lease) error {
	g.deletes.Add(1)
	return context.DeadlineExceeded
}

func TestUnconfirmedDeleteSurvivesUnrelatedAdapter(t *testing.T) {
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	defer n.Close(t.Context())
	local := netip.AddrPortFrom(state.Addresses[0].IP, 45454)
	router := netip.MustParseAddrPort("192.0.2.254:5351")
	state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1, Gateway: router.Addr()}}
	cfg := testSocketConfig(0)
	listen := cfg.ListenPacket
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if netip.MustParseAddrPort(address).Addr() != local.Addr() {
			return listen(network, address)
		}
		return &synctestPacketConn{addr: net.UDPAddrFromAddrPort(local), closed: make(chan struct{})}, nil
	}
	n.config.Sockets = socketauthority.New(cfg)
	g := &backupGateway{selector: gateway.PCP{Server: router, Egress: gateway.EgressID(1)}}
	n.config.Reachability.SetGateways(1, []reachability.Gateway{g})
	start := func(req AttemptRequest) *pionpeer.Connection {
		t.Helper()
		if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
			t.Fatal(err)
		}
		pc := h.startProvider(t, req)
		n.Maintain(t.Context())
		h.now = h.now.Add(reachability.DefaultHeadStart)
		n.Maintain(t.Context())
		return pc
	}
	first := attemptFor(1)
	pc := start(first)
	facts := n.config.Reachability.Facts()
	if len(facts) != 1 || facts[0].Endpoint.Local != local {
		t.Fatal("missing initial grant", facts)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	n.ClosePath(first.ProtocolSessionID, first.Binding.PeerPathID)
	n.Maintain(t.Context())
	state.Addresses = append(state.Addresses, networkstate.Address{IP: netip.MustParseAddr("10.30.1.7"), InterfaceIndex: 2})
	n.Maintain(t.Context())
	start(attemptFor(2))
	next := h.requests[1]
	if g.deletes.Load() != 1 || next.NetworkGenerationID == facts[0].Endpoint.Generation ||
		!slices.Contains(next.SocketLease.Endpoints(), local) {
		t.Fatal("expected a new generation to rebind the original port after deletion")
	}
	if len(next.MappedEndpoints) != 0 || len(next.CurrentMappings()) != 0 {
		t.Fatal("an unrelated adapter reopened a possible live mapping")
	}
	h.now = facts[0].ExpiresAt
	n.Maintain(t.Context())
	if got := next.CurrentMappings(); len(got) != 1 || got[0].Local != local {
		t.Fatal("mapping did not recover at the original deadline", got)
	}
}

func TestClosedPathCannotLendIdleMappingsToReboundPorts(t *testing.T) {
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	local := netip.AddrPortFrom(h.monitor.state.Addresses[0].IP, 45454)
	n.config.Sockets = socketauthority.New(socketauthority.Config{
		ListenPacket: func(string, string) (net.PacketConn, error) {
			return &synctestPacketConn{addr: net.UDPAddrFromAddrPort(local), closed: make(chan struct{})}, nil
		},
		ListenTCP: func(string, string) (net.Listener, error) {
			return &synctestListener{addr: net.TCPAddrFromAddrPort(local), closed: make(chan struct{})}, nil
		},
	})
	gw := &recoveryGateway{}
	auth := n.config.Reachability
	auth.SetGateways(1, []reachability.Gateway{gw})
	a, b := request(1), attemptFor(2)
	demand := func(req AttemptRequest, active bool) {
		t.Helper()
		if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, active); err != nil {
			t.Fatal(err)
		}
	}
	demand(a, true)
	pc := h.startProvider(t, a)
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	first := h.requests[0]
	if len(first.CurrentMappings()) != 2 {
		t.Fatal("expected UDP and TCP grants")
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	demand(a, false)
	h.now = h.now.Add(reachability.DefaultGrace / 2)
	demand(a, true)
	if len(auth.Facts()) != 2 || gw.creates.Load() != 2 || gw.deletes.Load() != 0 {
		t.Fatal("an idle interval on live sockets must preserve both grants")
	}
	// No demand or advertised facts remain to identify the ports at teardown.
	demand(a, false)
	n.ClosePath(a.ProtocolSessionID, a.Binding.PeerPathID)
	demand(b, true)
	h.startProvider(t, b)
	next := h.requests[1]
	if first.SocketLease.SameAllocation(next.SocketLease) || first.NetworkGenerationID != next.NetworkGenerationID {
		t.Fatal("expected fresh sockets in the same network generation")
	}
	if len(next.MappedEndpoints) != 0 || len(next.CurrentMappings()) != 0 {
		t.Fatal("new sockets inherited grants from an idle path", next.CurrentMappings())
	}
	n.Maintain(t.Context())
	if gw.deletes.Load() != 2 {
		t.Fatal("expected both retired leases to drain on the next pass")
	}
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	if len(next.CurrentMappings()) != 2 || gw.creates.Load() != 4 {
		t.Fatal("rebound sockets should obtain fresh grants after cleanup")
	}
}

func TestWarmRetryCannotInheritReleasedSelectedMapping(t *testing.T) {
	h := newHarness(t)
	n, state := h.native, &h.monitor.state
	defer n.Close(t.Context())
	local := netip.MustParseAddrPort("10.8.0.2:45454")
	router := netip.MustParseAddrPort("10.8.0.1:5351")
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/24")
	state.Addresses = append(state.Addresses, networkstate.Address{
		InterfaceIndex: 2, IP: local.Addr(), OnLinkPrefix: netip.MustParsePrefix("10.8.0.0/24"),
	})
	state.Routes = []networkstate.Route{
		{InterfaceIndex: 1, Family: 4, Metric: 100},
		{InterfaceIndex: 2, Family: 4, Gateway: router.Addr(), Metric: 10},
	}
	cfg := testSocketConfig(0)
	listen := cfg.ListenPacket
	port := local
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if netip.MustParseAddrPort(address).Addr() != local.Addr() {
			return listen(network, address)
		}
		return &synctestPacketConn{addr: net.UDPAddrFromAddrPort(port), closed: make(chan struct{})}, nil
	}
	n.config.Sockets = socketauthority.New(cfg)
	gw := &backupGateway{selector: gateway.PCP{Server: router, Egress: gateway.EgressID(2)}}
	auth := n.config.Reachability
	auth.SetGateways(1, []reachability.Gateway{gw})
	a, b := request(1), attemptFor(2)
	if _, err := n.SetDemand(a.ProtocolSessionID, a.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	pcA := h.startProvider(t, a)
	port = netip.AddrPortFrom(local.Addr(), local.Port()+1)
	pcB := h.startProvider(t, b)
	mapped, lan := h.requests[0], h.requests[1]
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	facts := auth.Facts()
	if len(facts) != 1 || facts[0].Endpoint.Local != local {
		t.Fatal("missing selected gateway grant", facts)
	}
	grant := facts[0]
	mapped.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		Protocol: "udp", LocalBase: local, LocalAddress: grant.External.Addr().String(), LocalPort: grant.External.Port(),
		RemoteAddress: "203.0.113.3", RemotePort: 5678,
	}})
	for _, ep := range lan.SocketLease.Endpoints() {
		if ep.Addr() == state.Addresses[0].IP {
			lan.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
				Protocol: "udp", LocalAddress: ep.Addr().String(), LocalPort: ep.Port(),
				RemoteAddress: "192.0.2.3", RemotePort: 5678,
			}})
		}
	}
	n.SetAdmitted(a.ProtocolSessionID, a.Binding, true)
	n.SetAdmitted(b.ProtocolSessionID, b.Binding, true)
	// A can finish on its selected port. B drops only its unused backup.
	state.Addresses[1].OnLinkPrefix = netip.MustParsePrefix("10.8.0.0/23")
	n.Maintain(t.Context())
	if mapped.SocketLease.Retired() || len(auth.Facts()) != 1 || lan.SocketLease.Retired() || len(lan.SocketLease.Endpoints()) != 1 {
		t.Fatal("a prefix change interrupted a selected path")
	}
	if err := pcA.Close(); err != nil {
		t.Fatal(err)
	}
	if !mapped.SocketLease.Retired() || len(auth.MappingsForSelection([]reachability.Endpoint{grant.Endpoint})) != 0 {
		t.Fatal("the selected grant outlived its restricted owner")
	}
	if err := pcB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := n.SetDemand(b.ProtocolSessionID, b.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	retry := request(2)
	retry.ProtocolSessionID = b.ProtocolSessionID
	port = local
	h.startProvider(t, retry)
	next := h.requests[2]
	if !next.SocketLease.SameAllocation(lan.SocketLease) || !slices.Contains(next.SocketLease.Endpoints(), local) ||
		next.NetworkGenerationID != grant.Endpoint.Generation {
		t.Fatal("expected the surviving allocation to rebind the released port")
	}
	if len(next.MappedEndpoints) != 0 || len(next.CurrentMappings()) != 0 {
		t.Fatal("the warm retry inherited a different owner's grant")
	}
	// The router never confirms deletion. Losing permission to advertise the
	// old lease does not give B permission to overwrite a possible live rule.
	n.Maintain(t.Context())
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	if gw.deletes.Load() != 1 || len(next.CurrentMappings()) != 0 {
		t.Fatal("unconfirmed deletion failed to protect the rebound port")
	}
}

func TestWarmRetryCannotInheritPrunedGateway(t *testing.T) {
	t.Run("gateway withdrawn", func(t *testing.T) {
		checkBackupRebind(t, func(s *networkstate.State) { s.Routes = s.Routes[:1] }, false)
	})
	t.Run("same gateway after prefix change", func(t *testing.T) {
		checkBackupRebind(t, func(s *networkstate.State) {
			s.Addresses[1].OnLinkPrefix = netip.MustParsePrefix("10.8.0.0/24")
		}, false)
	})
	t.Run("replacement link at the same address", func(t *testing.T) {
		checkBackupRebind(t, func(s *networkstate.State) { s.Addresses[1].AdapterID = "replacement" }, true)
	})
}

func checkBackupRebind(t *testing.T, change func(*networkstate.State), wantNewMapping bool) {
	t.Helper()
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	state := &h.monitor.state
	backup := netip.MustParseAddrPort("10.8.0.2:45454")
	router := netip.MustParseAddrPort("10.8.0.1:5351")
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: backup.Addr()})
	state.Routes = []networkstate.Route{
		{Family: 4, InterfaceIndex: 1, Metric: 5},
		{Family: 4, InterfaceIndex: 2, Gateway: router.Addr(), Metric: 100},
	}
	cfg := testSocketConfig(0)
	listen := cfg.ListenPacket
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		c, err := listen(network, address)
		if err == nil && c.LocalAddr().(*net.UDPAddr).AddrPort().Addr() == backup.Addr() {
			return addressedPacket{c, net.UDPAddrFromAddrPort(backup)}, nil
		}
		return c, err
	}
	n.config.Sockets = socketauthority.New(cfg)
	old := &backupGateway{selector: gateway.PCP{Server: router, Egress: gateway.EgressID(2)}}
	n.config.Reachability.SetGateways(1, []reachability.Gateway{old})
	req := request(1)
	if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	pc := h.startProvider(t, req)
	first := h.requests[0]
	primary := first.SocketLease.Endpoints()[0]
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	if !slices.ContainsFunc(first.CurrentMappings(), func(m pionpeer.MappedEndpoint) bool {
		return m.Local == backup
	}) {
		t.Fatal("expected a mapping on the backup port")
	}
	first.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		LocalAddress: primary.Addr().String(), LocalPort: primary.Port(), Protocol: "udp",
	}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	change(state)
	if len(state.Routes) == 1 {
		n.config.Reachability.SetGateways(2, nil)
	} else {
		n.config.Reachability.SetGateways(2, []reachability.Gateway{&backupGateway{selector: old.selector}})
	}
	n.Maintain(t.Context())
	if old.deletes.Load() != 1 || !slices.Equal(first.SocketLease.Endpoints(), []netip.AddrPort{primary}) {
		t.Fatal("only the backup binding should be lost")
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, request(2))
	retry := h.requests[1]
	if !first.SocketLease.SameAllocation(retry.SocketLease) ||
		!slices.Equal(retry.SocketLease.Endpoints(), []netip.AddrPort{primary, backup}) {
		t.Fatal("expected the same warm allocation and a new binding with the old port number")
	}
	if len(retry.MappedEndpoints) != 0 || len(retry.CurrentMappings()) != 0 {
		t.Fatal("a reused port inherited the old binding's mapping")
	}
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	if got := slices.ContainsFunc(retry.CurrentMappings(), func(m pionpeer.MappedEndpoint) bool {
		return m.Local == backup
	}); got != wantNewMapping {
		t.Fatalf("fresh mapping on rebound port = %t, want %t", got, wantNewMapping)
	}
}
