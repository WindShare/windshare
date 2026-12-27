package nativepeer

import (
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

func TestWarmRetryCannotInheritPrunedGateway(t *testing.T) {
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
	old := &selectedGateway{Selector: &gateway.PCP{Server: router, Egress: gateway.EgressID(2)}}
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
	state.Routes = state.Routes[:1]
	n.config.Reachability.SetGateways(2, nil)
	n.Maintain(t.Context())
	if !slices.Equal(first.SocketLease.Endpoints(), []netip.AddrPort{primary}) {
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
		t.Fatal("a reused port inherited the disconnected gateway's mapping")
	}
}
