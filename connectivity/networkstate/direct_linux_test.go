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

type routeSource struct{ state networkstate.State }

func (s *routeSource) Snapshot(context.Context) (networkstate.State, error) { return s.state, nil }

func TestLinuxSourceSpecificExitChangeReplacesDirectLease(t *testing.T) {
	_, tunnel, moved := networkstate.LinuxDualStackRoutes(t)
	source := &routeSource{state: tunnel}
	monitor := networkstate.NewMonitor(source, networkstate.DefaultDebounce)
	var elapsed atomic.Int64
	var lease *socketauthority.Lease
	closed := make(chan struct{})
	n, err := nativepeer.New(nativepeer.Config{
		Admission: nativepeer.NewAdmission(nativepeer.AdmissionClock{}),
		Monitor:   monitor,
		Now:       func() time.Time { return time.Unix(0, elapsed.Load()) },
		Sockets: socketauthority.New(socketauthority.Config{
			ListenPacket: testloopback.ListenPacketAs,
			ListenTCP:    testloopback.ListenTCPAs,
		}),
		Reachability: reachability.New(reachability.Config{}),
		Connect: func(base pion.Configuration, cfg pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			if lease == nil {
				onClosed := cfg.OnClosed
				cfg.OnClosed = func() {
					onClosed()
					close(closed)
				}
			}
			lease = cfg.SocketLease
			return pionpeer.NewPeerConnection(base, cfg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close(t.Context())
	req := nativepeer.AttemptRequest{
		ProtocolSessionID: [16]byte{1},
		Binding:           v2signal.Binding{PeerPathID: v2signal.PeerPathID{1}, AttemptID: v2signal.AttemptID{1}, AttemptSequence: 1},
	}
	pc, err := n.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	before, original := monitor.Current(), lease
	sourceIP := netip.MustParseAddr("2001:db8:1::10")
	if !slices.Contains(original.PrimaryAddresses(), sourceIP) {
		t.Fatal("missing the source affected by the route override")
	}
	source.state = moved
	n.Maintain(t.Context())
	if original.ActiveClaim() == nil {
		t.Fatal("an unsettled route sample revoked active ICE")
	}
	elapsed.Add(networkstate.DefaultDebounce.Nanoseconds())
	n.Maintain(t.Context())
	after := monitor.Current()
	if !slices.Equal(before.Routes(), after.Routes()) || !slices.Equal(before.Addresses(), after.Addresses()) ||
		before.EgressGenerationID() == after.EgressGenerationID() {
		t.Fatal("expected a source-specific exit change with identical candidate defaults")
	}
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || change.NetworkGenerationID != after.GenerationID() {
			t.Fatalf("wrong recovery notification: %+v", change)
		}
	default:
		t.Fatal("source-specific exit change failed to wake direct recovery")
	}
	const providerCloseTimeout = 5 * time.Second
	select {
	case <-closed:
	case <-time.After(providerCloseTimeout):
		t.Fatal("superseded ICE provider remained active")
	}
	req.Binding.Purpose = v2signal.Recovery
	req.Binding.AttemptSequence++
	req.Binding.AttemptID = v2signal.AttemptID{2}
	retry, err := n.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	if lease.SameAllocation(original) || lease.GenerationID() != after.GenerationID() || lease.ActiveClaim() == nil ||
		!slices.Contains(lease.PrimaryAddresses(), sourceIP) {
		t.Fatal("recovery did not claim fresh sockets on the new exit")
	}
}
