package nativepeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func TestWarmSenderAnnouncesNewForwardingOnlyOnce(t *testing.T) {
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	state := &h.monitor.state
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: netip.MustParseAddr("2001:db8::2")})
	state.Routes = []networkstate.Route{
		{Family: 4, InterfaceIndex: 1},
		{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2"), Metric: 10},
		{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::2%2"), Metric: 20},
	}
	cfg := testSocketConfig(0)
	listen := cfg.ListenPacket
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if network == "udp6" {
			return nil, net.ErrClosed
		}
		return listen(network, address)
	}
	n.config.Sockets = socketauthority.New(cfg)
	req := request(1)
	if err := h.startProvider(t, req).Close(); err != nil {
		t.Fatal(err)
	}
	lease := h.requests[0].SocketLease
	var sent []protocolsession.PeerPathControlKind
	flush := func() {
		n.Maintain(t.Context())
		n.flushSessionControls(t.Context(), req.ProtocolSessionID, func(_ context.Context, body []byte) error {
			control, err := protocolsession.DecodePeerPathControl(body)
			if err != nil {
				t.Fatal(err)
			}
			sent = append(sent, control.Kind)
			return nil
		})
	}
	state.Routes[2].Metric++
	flush()
	if len(sent) != 0 {
		t.Fatal("backup metric churn woke recovery")
	}
	// Both gateways remain eligible. Only the preferred forwarding hop changes.
	state.Routes[1].Metric = 30
	flush()
	if n.NetworkGeneration() != lease.GenerationID() || !slices.Equal(sent, []protocolsession.PeerPathControlKind{protocolsession.PeerPathNetworkChanged}) {
		t.Fatal("missed a new exit on the retained plan", sent)
	}
	flush()
	state.Routes = slices.Delete(state.Routes, 1, 2)
	flush()
	if len(sent) != 1 {
		t.Fatal("duplicate observation or loss of a backup triggered another attempt", sent)
	}
}

func TestPartialNetworkReplacementPreservesSelectedMappingAndWarmPorts(t *testing.T) {
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	ip6 := netip.MustParseAddr("2001:db8::10")
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: ip6})
	h.monitor.state.Routes = []networkstate.Route{
		{Family: 4, InterfaceIndex: 1, Gateway: netip.MustParseAddr("192.0.2.254")},
		{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2")},
	}
	bind6 := false
	cfg := testSocketConfig(0)
	listen := cfg.ListenPacket
	cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
		if network == "udp6" && !bind6 {
			return nil, errors.New("IPv6 unavailable")
		}
		return listen(network, address)
	}
	n.config.Sockets = socketauthority.New(cfg)
	n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: []reachability.Gateway{&mappedGateway{}}})
	req := request(1)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	first := h.startProvider(t, req)
	lease := h.requests[0].SocketLease
	port := lease.Endpoints()[0]
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	select {
	case change := <-changes:
		if !change.LocalMappingReady {
			t.Fatal(change)
		}
	default:
		t.Fatal("missing initial mapping")
	}
	h.requests[0].Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: port.Addr().String(), LocalPort: port.Port(), Protocol: "udp"}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	bind6 = true
	other := attemptFor(2)
	h.startProvider(t, other)
	n.SetAdmitted(other.ProtocolSessionID, other.Binding, true)
	second := h.requests[1].SocketLease
	h.monitor.state.Routes[1].Gateway = netip.MustParseAddr("fe80::2%2")
	n.Maintain(t.Context())
	if lease.ActiveClaim() == nil || second.ActiveClaim() != nil || n.NetworkGeneration() == lease.GenerationID() {
		t.Fatal("IPv6 replacement did not isolate the two receivers")
	}
	if facts := n.config.Reachability.Facts(); len(facts) != 1 || facts[0].Endpoint.Local != port || facts[0].GatewayID == "" {
		t.Fatal("selected mapping lost during unrelated recovery", facts)
	}
	select {
	case change := <-changes:
		t.Fatalf("unrelated recovery sent to IPv4 receiver: %+v", change)
	default:
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, request(2))
	retry := h.requests[2].SocketLease
	if !lease.SameAllocation(retry) || !slices.Contains(retry.Endpoints(), port) || !slices.Contains(retry.PrimaryAddresses(), ip6) {
		t.Fatal("warm retry failed to retain IPv4 and recover IPv6")
	}
	h.monitor.state.Routes[1].Gateway = netip.MustParseAddr("fe80::3%2")
	n.Maintain(t.Context())
	if retry.ActiveClaim() != nil {
		t.Fatal("the recovered IPv6 socket did not acquire a dependency on its exit")
	}
}

func TestNewCandidateUpdatesAdmissionWithoutDroppingActiveProvider(t *testing.T) {
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	n.automaticReachability = true
	req := request(1)
	h.startProvider(t, req)
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	lease := h.requests[0].SocketLease
	claim := lease.ActiveClaim()
	queued, err := n.PrepareAttempt(t.Context(), attemptFor(2))
	if err != nil {
		t.Fatal(err)
	}
	defer queued.Close()
	ip := netip.MustParseAddr("2001:db8::10")
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: ip})
	h.monitor.state.Routes = []networkstate.Route{{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2")}}
	n.Maintain(t.Context())
	if queued.ctx.Err() == nil || claim == nil || lease.ActiveClaim() != claim {
		t.Fatal("new mandatory IP must invalidate a frozen reservation without closing existing ICE")
	}
	h.startProvider(t, attemptFor(3))
	fresh := h.requests[1].SocketLease
	if !slices.Contains(fresh.PrimaryAddresses(), ip) || !n.config.Reachability.HasApplicableGateway(reachability.Endpoint{
		Generation: fresh.GenerationID(), Egress: "2", Local: netip.AddrPortFrom(ip, 1234), Protocol: reachability.UDP,
	}) {
		t.Fatal("new allocation missed the updated candidate or gateway catalog")
	}
	h.monitor.state.Addresses[0].Deprecated = true
	n.Maintain(t.Context())
	if lease.ActiveClaim() != nil || fresh.ActiveClaim() != nil {
		t.Fatal("loss of shared IPv4 failed to retire both generations")
	}
}

func TestNetworkReplacementRecoversBothReceiversWithoutRetryingAccelerator(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	// The new network needs two sockets per receiver, leaving no room for
	// the old accelerator even though it used just one socket.
	n.config.Sockets = testSocketAuthority(t, 4)
	const primary, accelerator = 1, 2
	first := startAdmittedPath(t, n, 1, primary, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 1, accelerator, v2signal.ThroughputExploration)
	second := startAdmittedPath(t, n, 2, primary, v2signal.InitialConnectivity)

	// Keep the last physical reference alive independently of ICE teardown.
	n.mu.Lock()
	hold, err := n.paths[pathKey{[16]byte{1}, v2signal.PeerPathID{accelerator}}].lease.Retain()
	n.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	state := &n.config.Monitor.(*testMonitor).state
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: netip.MustParseAddr("192.0.2.2")})
	n.Maintain(t.Context())
	if err := errors.Join(first.Close(), extra.Close(), second.Close()); err != nil {
		t.Fatal(err)
	}

	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{primary}
	retry.Binding.Purpose = v2signal.Recovery
	firstRetry, err := n.PrepareAttemptWithin(t.Context(), retry, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer firstRetry.Close()
	retry.ProtocolSessionID = [16]byte{2}
	if p, err := n.PrepareAttemptWithin(t.Context(), retry, 0); !errors.Is(err, socketauthority.ErrCapacity) {
		p.Close()
		t.Fatal("credited the accelerator before physical release", err)
	}
	if err := hold.Close(); err != nil {
		t.Fatal(err)
	}
	secondRetry, err := n.PrepareAttemptWithin(t.Context(), retry, 0)
	if err != nil {
		t.Fatal("retired accelerator still blocks the second receiver", err)
	}
	secondRetry.Close()
}

func TestMetricRefreshPreservesAdmittedPathUntilExitChanges(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	monitor := n.config.Monitor.(*testMonitor)
	monitor.state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1, Gateway: netip.MustParseAddr("192.0.2.254"), Metric: 20}}
	req := request(1)
	prepared, err := n.PrepareAttempt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := prepared.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := prepared.path.lease
	monitor.state.Routes[0].Metric = 40
	n.Maintain(t.Context())
	if prepared.ctx.Err() != nil || n.NetworkGeneration() != lease.GenerationID() || prepared.path.lease != lease {
		t.Fatal("cost update retired a healthy provider or changed its allocation")
	}
	select {
	case change := <-changes:
		t.Fatalf("spurious peer restart: %+v", change)
	default:
	}
	monitor.state.Routes[0].Gateway = netip.MustParseAddr("192.0.2.253")
	n.Maintain(t.Context())
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || change.NetworkGenerationID != n.NetworkGeneration() || prepared.ctx.Err() == nil {
			t.Fatalf("new next hop did not replace the provider: %+v", change)
		}
	default:
		t.Fatal("missed next hop replacement")
	}
}

func TestDarwinScopeChangeRefreshesNewAllocationsWithoutRevokingLiveSockets(t *testing.T) {
	_, clock, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	monitor := n.config.Monitor.(*testMonitor)
	wifi, wired := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.3.1")
	monitor.state = networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 1, Class: networkstate.ClassWiFi, IP: wifi},
			{InterfaceIndex: 2, Class: networkstate.ClassEthernet, IP: wired},
			{InterfaceIndex: 2, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("2001:db8::1")},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 1, Family: 4, Scope: networkstate.ScopeGlobal, Gateway: netip.MustParseAddr("192.0.2.254")},
			{InterfaceIndex: 2, Family: 4, Scope: networkstate.ScopeInterface, Gateway: netip.MustParseAddr("192.0.3.254")},
			{InterfaceIndex: 2, Family: 6, Scope: networkstate.ScopeGlobal, Gateway: netip.MustParseAddr("fe80::1%2")},
		},
	}
	start := func(req AttemptRequest) *PreparedAttempt {
		t.Helper()
		p, err := n.PrepareAttempt(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		pc, err := p.Start(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		return p
	}
	req := request(1)
	active := start(req)
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := active.path.lease
	previous := lease.GenerationID()
	checkRetained := func() {
		t.Helper()
		n.Maintain(t.Context())
		snapshot, _, err := monitor.Poll(t.Context(), clock.Now())
		if err != nil || snapshot.EgressGenerationID() <= previous {
			t.Fatalf("scope change missed by outbound subscribers: %v, %v", snapshot, err)
		}
		previous = snapshot.EgressGenerationID()
		if active.ctx.Err() != nil || active.path.lease != lease || n.NetworkGeneration() != lease.GenerationID() {
			t.Fatal("scope change revoked an admitted path")
		}
		select {
		case change := <-changes:
			t.Fatalf("spurious direct restart: %+v", change)
		default:
		}
	}
	routes := monitor.state.Routes
	routes[2].Scope = networkstate.ScopeInterface
	checkRetained()
	routes[0].Scope, routes[1].Scope = networkstate.ScopeInterface, networkstate.ScopeGlobal
	checkRetained()
	fresh := start(attemptFor(2))
	if lease.PrimaryAddresses()[0] != wifi || fresh.path.lease.PrimaryAddresses()[0] != wired {
		t.Fatal("new uplink preference lost or applied to a live lease")
	}
	routes[1].Gateway = netip.MustParseAddr("192.0.3.253")
	n.Maintain(t.Context())
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || active.ctx.Err() == nil || fresh.ctx.Err() == nil {
			t.Fatalf("gateway replacement did not retire the old sockets: %+v", change)
		}
	default:
		t.Fatal("missed gateway replacement")
	}
}

func TestUnselectedIPv6RotationKeepsAdmittedProviderAndLease(t *testing.T) {
	_, clock, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	spare := netip.MustParseAddr("2001:db8::1")
	rotated := netip.MustParseAddr("2001:db8::3")
	source := &countingNetworkSource{state: networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 1, IP: netip.MustParseAddr("192.0.2.1")},
			{InterfaceIndex: 1, IP: spare},
			{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")},
		},
		Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.254")}},
	}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Now: clock.Now})
	defer watcher.Close()
	n.config.Monitor = watcher
	req := request(1)
	prepared, err := n.PrepareAttempt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := prepared.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := prepared.path.lease
	if lease.HostOnly() != spare {
		t.Fatal("missing standby socket")
	}
	settle := func() {
		// Advance both samples through the real debounce without waiting on a ticker.
		for range 2 {
			clock.advance(networkstate.DefaultPollInterval)
			n.Maintain(t.Context())
		}
	}
	source.state.Addresses[2].IP = rotated
	settle()
	if seen := watcher.Current(); seen.GenerationID() != 2 || !slices.Contains(seen.LocalAddresses(), rotated) {
		t.Fatalf("rotation missing from host observations: %v", seen.LocalAddresses())
	}
	if n.NetworkGeneration() != 1 || prepared.ctx.Err() != nil {
		t.Fatalf("unrelated rotation replaced direct generation: %d, %v", n.NetworkGeneration(), prepared.ctx.Err())
	}
	select {
	case change := <-changes:
		t.Fatalf("spurious peer restart: %+v", change)
	default:
	}
	retained, err := lease.Retain()
	if err != nil {
		t.Fatal(err)
	}
	_ = retained.Close()
	retry, err := n.PrepareAttempt(t.Context(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	if retry.generation != lease.GenerationID() || retry.path.lease != lease {
		t.Error("retry left the live socket generation")
	}
	retry.Close()

	source.state.Addresses[1].Deprecated = true
	settle()
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || change.NetworkGenerationID != watcher.Current().GenerationID() || prepared.ctx.Err() == nil {
			t.Fatalf("replacement did not retire old provider: %+v", change)
		}
	default:
		t.Fatal("lost selected standby change")
	}
}

func TestDelayedObservationCannotUndoNewerUnselectedRotation(t *testing.T) {
	h := newHarness(t)
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
	h.native.Maintain(t.Context())
	h.monitor.state.Addresses[0].IP = netip.MustParseAddr("192.0.2.2")
	stale, _, _ := h.monitor.Poll(t.Context(), h.now)
	h.monitor.state.Addresses[0].IP = netip.MustParseAddr("192.0.2.1")
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")})
	h.native.Maintain(t.Context())
	if h.native.applySnapshot(stale) || h.native.NetworkGeneration() != 1 {
		t.Fatal("out-of-order poll superseded the last observation")
	}
}
