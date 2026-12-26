package nativepeer

import (
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func TestStandbyPreservesNextReceiverAdmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		warm bool
	}{
		{"fresh", false},
		{"warm retry", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, makeNative := newAdmissionFixture(t, 0)
			n := makeNative()
			// Three complete two-address paths fit, with no exploration to reclaim.
			n.config.Sockets = testSocketAuthority(t, 6)
			state := &n.config.Monitor.(*testMonitor).state
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: netip.MustParseAddr("192.0.2.2")})
			startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
			req := request(1)
			if tc.warm {
				first := startAdmittedPath(t, n, 1, 2, v2signal.InitialConnectivity)
				if err := first.Close(); err != nil {
					t.Fatal(err)
				}
				req = request(2)
				req.Binding.Purpose = v2signal.Recovery
			}
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
			pc, err := n.NewPeerConnection(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)

			// No one will release capacity. Require an immediate grant.
			next, err := n.PrepareAttemptWithin(t.Context(), attemptFor(3), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
		})
	}
}

func TestUnboundStandbyChangesKeepDirectAndWarmRetry(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capacity     int
		wantFailures int
	}{
		{"bind failed", socketauthority.DefaultUDPCapacity, 1},
		{"only primary fits", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, clock, makeNative := newAdmissionFixture(t, 0)
			n := makeNative()
			old := netip.MustParseAddr("2001:db8::1")
			next := netip.MustParseAddr("2001:db8::2")
			config := testSocketConfig(tc.capacity)
			listen := config.ListenPacket
			failed := 0
			config.ListenPacket = func(network, address string) (net.PacketConn, error) {
				if address == netip.AddrPortFrom(old, 0).String() {
					failed++
					return nil, errors.New("address unavailable")
				}
				return listen(network, address)
			}
			n.config.Sockets = socketauthority.New(config)
			monitor := n.config.Monitor.(*testMonitor)
			state := &monitor.state
			state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 4}}
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: old, ValidUntil: clock.Now().Add(time.Second)})
			req := request(1)
			attempt, err := n.PrepareAttempt(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			pc, err := attempt.Start(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
			changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
			if err != nil {
				t.Fatal(err)
			}
			lease := attempt.path.lease
			if lease.HostOnly().IsValid() || failed != tc.wantFailures {
				t.Fatalf("unexpected standby allocation: %v, failures=%d", lease.HostOnly(), failed)
			}

			clock.advance(time.Second)
			n.Maintain(t.Context())
			if attempt.ctx.Err() != nil || n.NetworkGeneration() != lease.GenerationID() {
				t.Fatal("expired unbound standby retired a healthy provider")
			}
			state.Addresses[1] = networkstate.Address{InterfaceIndex: 1, IP: next}
			n.Maintain(t.Context())
			if attempt.ctx.Err() != nil || n.NetworkGeneration() != lease.GenerationID() {
				t.Fatal("new optional standby retired a healthy provider")
			}
			select {
			case change := <-changes:
				t.Fatalf("spurious restart: %+v", change)
			default:
			}

			if err := pc.Close(); err != nil {
				t.Fatal(err)
			}
			retry, err := n.NewPeerConnection(t.Context(), request(2))
			if err != nil {
				t.Fatal(err)
			}
			defer retry.Close()
			if !lease.SameAllocation(attempt.path.lease) {
				t.Fatal("standby change discarded warm primary sockets")
			}
			if failed != tc.wantFailures {
				t.Fatal("warm retry attempted an expired standby")
			}
			if tc.capacity > 1 {
				if lease.HostOnly() != next || len(lease.TCPEndpoints()) != 2 {
					t.Fatalf("warm retry missed the current standby: UDP=%v TCP=%v", lease.Endpoints(), lease.TCPEndpoints())
				}
				if udp, tcp := lease.PrimaryEndpoints(); len(udp) != 1 || len(tcp) != 1 {
					t.Fatalf("standby became eligible for public discovery: %v %v", udp, tcp)
				}
				second, err := n.PrepareAttempt(t.Context(), attemptFor(2))
				if err != nil {
					t.Fatal(err)
				}
				fresh, err := second.Start(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer fresh.Close()
				if got := second.path.lease.HostOnly(); got != next {
					t.Fatalf("new path bound %v, want %v", got, next)
				}
			}
		})
	}
}

func TestPreparedAttemptBindsLatestStandby(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	state := &n.config.Monitor.(*testMonitor).state
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
	attempt, err := n.PrepareAttempt(t.Context(), request(1))
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()
	next := netip.MustParseAddr("2001:db8::2")
	state.Addresses[1].IP = next
	n.Maintain(t.Context())
	pc, err := attempt.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if got := attempt.path.lease.HostOnly(); got != next {
		t.Fatalf("prepared attempt bound %v, want %v", got, next)
	}
}

func TestHigherRankedStandbyDoesNotEvictAnAvailableBinding(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	state := &n.config.Monitor.(*testMonitor).state
	original := networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")}
	preferred := networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")}
	state.Addresses = append(state.Addresses, original)
	first, err := n.PrepareAttempt(t.Context(), request(1))
	if err != nil {
		t.Fatal(err)
	}
	pc, err := first.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	lease := first.path.lease
	state.Addresses = append(state.Addresses, preferred)
	n.Maintain(t.Context())
	if first.ctx.Err() != nil || lease.HostOnly() != original.IP {
		t.Fatal("adding a better standby evicted a working socket")
	}
	second, err := n.PrepareAttempt(t.Context(), attemptFor(2))
	if err != nil {
		t.Fatal(err)
	}
	other, err := second.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if second.path.lease.HostOnly() != preferred.IP {
		t.Fatal("fresh path missed the preferred standby")
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	retry, err := n.NewPeerConnection(t.Context(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	if !lease.SameAllocation(first.path.lease) {
		t.Fatal("retry replaced a still-valid binding")
	}
	state.Addresses[1].Deprecated = true
	n.Maintain(t.Context())
	if n.NetworkGeneration() == lease.GenerationID() {
		t.Fatal("lost dependency on a still-bound lower-ranked address")
	}
}

func TestHostOnlyLANStillRequiresItsSoleAddress(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	state := &n.config.Monitor.(*testMonitor).state
	state.Addresses[0].IP = netip.MustParseAddr("2001:db8::1")
	attempt, err := n.PrepareAttempt(t.Context(), request(1))
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Close()
	state.Addresses[0].IP = netip.MustParseAddr("2001:db8::2")
	n.Maintain(t.Context())
	if attempt.ctx.Err() == nil || n.NetworkGeneration() == attempt.generation {
		t.Fatal("a host-only reservation survived loss of its required address")
	}
}
