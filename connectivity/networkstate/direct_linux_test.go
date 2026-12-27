//go:build linux

package networkstate_test

import (
	"context"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/internal/testloopback"
)

func TestLinuxDualStackKeepsPhysicalCandidatesAndDiscovery(t *testing.T) {
	lan, tunnel, _ := networkstate.LinuxDualStackRoutes(t)
	v4, v6 := netip.MustParseAddr("192.168.1.10"), netip.MustParseAddr("2001:db8:1::10")
	router4, router6 := netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("fe80::1%2")
	for _, tc := range []struct {
		name  string
		state networkstate.State
		want  []netip.Addr
	}{
		{"LAN", lan, []netip.Addr{v4, v6}},
		{"split VPN", tunnel, []netip.Addr{v4, v6, netip.MustParseAddr("10.8.0.2"), netip.MustParseAddr("2001:db8:2::2")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observer networkstate.Observer
			snapshot, _ := observer.Observe(tc.state, time.Now())
			if got := hostaddress.PlanFor(snapshot).SocketPlan().Primary; !slices.Equal(got, tc.want) {
				t.Fatalf("primary candidates %v, want %v", got, tc.want)
			}
			// A gatewayless tunnel can route both families without taking
			// over either router's mapping or SSDP discovery interface.
			pcp := make(map[netip.Addr]string)
			pmp := make(map[netip.Addr]string)
			discovery := make(map[netip.Addr]netip.Addr)
			for _, client := range gateway.Defaults(snapshot, nil) {
				switch g := client.(type) {
				case *gateway.PCP:
					pcp[g.Server.Addr()] = g.Egress
				case *gateway.NATPMP:
					pmp[g.Server.Addr()] = g.Egress
				case *upnp.Auto:
					discovery[g.Gateway] = g.DiscoveryLocal
				}
			}
			physical := gateway.EgressID(2)
			if pcp[router4] != physical || pcp[router6] != physical || pmp[router4] != physical ||
				discovery[router4] != v4 || discovery[router6] != netip.MustParseAddr("fe80::10%2") {
				t.Fatalf("physical router discovery: PCP %v, NAT-PMP %v, SSDP %v", pcp, pmp, discovery)
			}
		})
	}
}

func TestLinuxGatewayCoverageBySource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		upperIndex uint32
		allowLocal bool
	}{
		{"both halves displaced on the same link", 2, false},
		{"other link does not disqualify a local backup", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := netip.MustParseAddr("2001:db8:2::10")
			state := networkstate.LinuxGatewayCoverage(t, "fe80::a", tc.upperIndex,
				networkstate.Address{IP: other, InterfaceIndex: 2, Class: networkstate.ClassEthernet})
			snap, _ := (&networkstate.Observer{}).Observe(state, time.Now())
			local := state.Addresses[0].IP
			clients := gateway.Defaults(snap, nil)
			for ip, allowed := range map[netip.Addr]bool{local: tc.allowLocal, other: true} {
				req := reachability.Request{Endpoint: reachability.Endpoint{
					Egress: gateway.EgressID(2), Local: netip.AddrPortFrom(ip, 4000), Protocol: reachability.UDP,
				}}
				var got []netip.Addr
				for _, client := range clients {
					if pcp, ok := client.(*gateway.PCP); ok && pcp.Applicable(req) {
						got = append(got, pcp.Server.Addr())
					}
				}
				var want []netip.Addr
				if allowed {
					want = []netip.Addr{netip.MustParseAddr("fe80::a%2")}
				}
				if !slices.Equal(got, want) {
					t.Errorf("source %v: eligible PCP routers %v, want %v", ip, got, want)
				}
			}
			plan := hostaddress.PlanFor(snap).SocketPlan()
			if !slices.Contains(plan.Primary, other) || slices.Contains(plan.Primary, local) != tc.allowLocal ||
				(!tc.allowLocal && plan.HostOnly != local) {
				t.Errorf("unexpected uplink or LAN standby: %+v", plan)
			}
		})
	}
}

func TestLinuxGatewayCoverageFollowsUsableSources(t *testing.T) {
	other := networkstate.Address{IP: netip.MustParseAddr("2001:db8:2::10"), InterfaceIndex: 2, Class: networkstate.ClassEthernet}
	state := networkstate.LinuxGatewayCoverage(t, "fe80::a", 2, other)
	var observer networkstate.Observer
	state.Addresses[0].Tentative = true
	before, _ := observer.Observe(state, time.Now())
	if routes := before.Routes(); len(routes) != 1 || routes[0].Source.IsValid() {
		t.Fatalf("inactive selector expanded the interface default: %v", routes)
	}
	// A link-local address remains available for discovery but cannot
	// keep the router eligible once its last usable source disappears.
	state.Addresses[0].Tentative = false
	state.Addresses[2].Deprecated = true
	after, _ := observer.Observe(state, time.Now())
	if clients := gateway.Defaults(after, nil); len(clients) != 0 {
		t.Fatalf("no source can use the old router: %v", after.Routes())
	}
}

type routeSource struct{ state networkstate.State }

func (s *routeSource) Snapshot(context.Context) (networkstate.State, error) { return s.state, nil }

type directFixture struct {
	source  *routeSource
	monitor *networkstate.Monitor
	elapsed atomic.Int64
	native  *nativepeer.NativePeerConnectivity
	request nativepeer.AttemptRequest
	lease   *socketauthority.Lease
	closed  chan struct{}
	changes <-chan nativepeer.Change
}

func newDirectFixture(t *testing.T, state networkstate.State) *directFixture {
	t.Helper()
	source := &routeSource{state: state}
	monitor := networkstate.NewMonitor(source, networkstate.DefaultDebounce)
	f := &directFixture{source: source, monitor: monitor, closed: make(chan struct{})}
	n, err := nativepeer.New(nativepeer.Config{
		Admission: nativepeer.NewAdmission(nativepeer.AdmissionClock{}),
		Monitor:   monitor,
		Now:       func() time.Time { return time.Unix(0, f.elapsed.Load()) },
		Sockets: socketauthority.New(socketauthority.Config{
			ListenPacket: testloopback.ListenPacketAs,
			ListenTCP:    testloopback.ListenTCPAs,
		}),
		Reachability: reachability.New(reachability.Config{}),
		Connect: func(base pion.Configuration, cfg pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			if f.lease == nil {
				onClosed := cfg.OnClosed
				cfg.OnClosed = func() {
					onClosed()
					close(f.closed)
				}
			}
			f.lease = cfg.SocketLease
			return pionpeer.NewPeerConnection(base, cfg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.native = n
	t.Cleanup(func() { n.Close(context.Background()) })
	req := nativepeer.AttemptRequest{
		ProtocolSessionID: [16]byte{1},
		Binding:           v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
	}
	pc, err := n.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	f.request, f.changes = req, changes
	return f
}

func (f *directFixture) settle(t *testing.T, state networkstate.State) networkstate.Snapshot {
	t.Helper()
	f.source.state = state
	f.native.Maintain(t.Context())
	if f.lease.ActiveClaim() == nil {
		t.Fatal("an unsettled route sample revoked active ICE")
	}
	f.elapsed.Add(networkstate.DefaultDebounce.Nanoseconds())
	f.native.Maintain(t.Context())
	return f.monitor.Current()
}

func TestLinuxStableExitsKeepDirectLease(t *testing.T) {
	for _, tc := range networkstate.LinuxStableTransitions(t) {
		t.Run(tc.Name, func(t *testing.T) {
			f := newDirectFixture(t, tc.Before)
			initial := f.monitor.Current()
			claim := f.lease.ActiveClaim()
			for _, state := range []networkstate.State{tc.After, tc.Before} {
				next := f.settle(t, state)
				if initial.EgressGenerationID() != next.EgressGenerationID() ||
					f.native.NetworkGeneration() != initial.GenerationID() || f.lease.ActiveClaim() != claim {
					t.Fatalf("unrelated change replaced live sockets: egress %d -> %d, direct %d -> %d",
						initial.EgressGenerationID(), next.EgressGenerationID(), initial.GenerationID(), f.native.NetworkGeneration())
				}
				select {
				case change := <-f.changes:
					t.Fatalf("unexpected recovery: %+v", change)
				default:
				}
			}
		})
	}
}

func TestLinuxSourceSpecificExitChangeReplacesDirectLease(t *testing.T) {
	_, tunnel, moved := networkstate.LinuxDualStackRoutes(t)
	f := newDirectFixture(t, tunnel)
	before, original := f.monitor.Current(), f.lease
	sourceIP := netip.MustParseAddr("2001:db8:1::10")
	if !slices.Contains(original.PrimaryAddresses(), sourceIP) {
		t.Fatal("missing the source affected by the route override")
	}
	after := f.settle(t, moved)
	if !slices.Equal(before.Routes(), after.Routes()) || !slices.Equal(before.Addresses(), after.Addresses()) ||
		before.EgressGenerationID() == after.EgressGenerationID() {
		t.Fatal("expected a source-specific exit change with identical candidate defaults")
	}
	select {
	case change := <-f.changes:
		if !change.LocalNetworkChanged || change.NetworkGenerationID != after.GenerationID() {
			t.Fatalf("wrong recovery notification: %+v", change)
		}
	default:
		t.Fatal("source-specific exit change failed to wake direct recovery")
	}
	const providerCloseTimeout = 5 * time.Second
	select {
	case <-f.closed:
	case <-time.After(providerCloseTimeout):
		t.Fatal("superseded ICE provider remained active")
	}
	req := f.request
	req.Binding.Purpose = v2signal.Recovery
	req.Binding.AttemptSequence++
	req.Binding.AttemptID = v2signal.AttemptID{2}
	retry, err := f.native.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	lease := f.lease
	if lease.SameAllocation(original) || lease.GenerationID() != after.GenerationID() || lease.ActiveClaim() == nil ||
		!slices.Contains(lease.PrimaryAddresses(), sourceIP) {
		t.Fatal("recovery did not claim fresh sockets on the new exit")
	}
}
