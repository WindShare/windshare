package networkstate_test

import (
	"context"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/internal/testloopback"
)

type routeSource struct {
	state  networkstate.State
	lookup networkstate.PathLookup
}

func (s *routeSource) Snapshot(context.Context) (networkstate.State, error) { return s.state, nil }
func (s *routeSource) PathLookup() networkstate.PathLookup                  { return s.lookup }

type directFixture struct {
	source  *routeSource
	monitor *networkstate.Monitor
	elapsed atomic.Int64
	native  *nativepeer.NativePeerConnectivity
	request nativepeer.AttemptRequest
	lease   *socketauthority.Lease
	observe func(pionpeer.Event)
	closed  chan struct{}
	changes <-chan nativepeer.Change
}

func newDirectFixture(t *testing.T, state networkstate.State) *directFixture {
	return newDirectWithListener(t, state, testloopback.ListenPacketAs)
}

func newDirectWithListener(t *testing.T, state networkstate.State, listen socketauthority.ListenPacket) *directFixture {
	t.Helper()
	return newDirectFromSource(t, &routeSource{state: state}, listen)
}

func newDirectFromSource(t *testing.T, source *routeSource, listen socketauthority.ListenPacket) *directFixture {
	t.Helper()
	monitor := networkstate.NewMonitor(source, networkstate.DefaultDebounce)
	f := &directFixture{source: source, monitor: monitor, closed: make(chan struct{})}
	n, err := nativepeer.New(nativepeer.Config{
		Admission: nativepeer.NewAdmission(nativepeer.AdmissionClock{}),
		Monitor:   monitor,
		Now:       func() time.Time { return time.Unix(0, f.elapsed.Load()) },
		Sockets: socketauthority.New(socketauthority.Config{
			ListenPacket: listen,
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
			f.observe = cfg.Observe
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
	f.request = req
	f.changes = f.admit(t, req)
	return f
}

func (f *directFixture) admit(t *testing.T, req nativepeer.AttemptRequest) <-chan nativepeer.Change {
	t.Helper()
	n := f.native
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
	return changes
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

func (f *directFixture) selectPeer(remote string) {
	local := f.lease.Endpoints()[0]
	f.observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
		Protocol: "udp", LocalType: "host", RemoteType: "host",
		LocalAddress: local.Addr().String(), LocalPort: local.Port(), RemoteAddress: remote, RemotePort: 5555,
	}})
}

func (f *directFixture) checkRedirect(t *testing.T, next networkstate.State, keep bool) {
	t.Helper()
	before := f.monitor.Current()
	f.checkPathChange(t, next, keep)
	after := f.monitor.Current()
	if before.EgressGenerationID() == after.EgressGenerationID() {
		t.Fatal("new traffic missed the redirect")
	}
}

func (f *directFixture) checkPathChange(t *testing.T, next networkstate.State, keep bool) {
	t.Helper()
	claim := f.lease.ActiveClaim()
	f.settle(t, next)
	if keep {
		if claim == nil || f.lease.ActiveClaim() != claim || f.lease.Retired() {
			t.Fatal("unrelated route change revoked the selected pair")
		}
		select {
		case change := <-f.changes:
			t.Fatalf("unnecessary recovery: %+v", change)
		default:
		}
		return
	}
	if !f.lease.Retired() {
		t.Fatal("kept a changed or unconfirmed path")
	}
	select {
	case change := <-f.changes:
		if !change.ReplacesNetwork() {
			t.Fatal(change)
		}
	default:
		t.Fatal("missing recovery")
	}
}

func TestSelectedPeerAcrossPrefixChange(t *testing.T) {
	for _, tc := range []struct {
		name, source, peer, gateway string
		bits                        int
		keep                        bool
	}{
		{"neighbor", "192.0.2.1", "192.0.2.3", "192.0.2.126", 24, true},
		{"neighbor now routed", "192.0.2.1", "192.0.2.200", "192.0.2.126", 24, false},
		{"unchanged public hop", "192.0.2.1", "203.0.113.3", "192.0.2.126", 24, true},
		{"unresolved peer", "192.0.2.1", "peer.local", "192.0.2.126", 24, false},
		{"host-only neighbor", "2001:db8::1", "2001:db8::3", "", 64, true},
		{"host-only peer unreachable", "2001:db8::1", "2001:db8::8000:0:0:3", "", 64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip := netip.MustParseAddr(tc.source)
			local := networkstate.Address{IP: ip, InterfaceIndex: 1, OnLinkPrefix: netip.PrefixFrom(ip, tc.bits).Masked()}
			state := networkstate.State{Addresses: []networkstate.Address{local}}
			if tc.gateway != "" {
				state.Routes = []networkstate.Route{{Family: 4, InterfaceIndex: 1, Gateway: netip.MustParseAddr(tc.gateway)}}
			}
			f := newDirectFixture(t, state)
			f.selectPeer(tc.peer)
			ports := f.lease.Endpoints()
			before := f.monitor.Current()
			state.Addresses[0].OnLinkPrefix = netip.PrefixFrom(ip, tc.bits+1).Masked()
			f.checkPathChange(t, state, tc.keep)
			after := f.monitor.Current()
			if before.GenerationID() == after.GenerationID() || after.Addresses()[0].OnLinkPrefix != state.Addresses[0].OnLinkPrefix {
				t.Fatal("prefix change was not published for new peers")
			}
			if tc.keep && !slices.Equal(ports, f.lease.Endpoints()) {
				t.Fatal("a prefix edit replaced an unaffected socket")
			}
			if tc.gateway != "" && (!before.State().SameGatewayInputs(after.State()) || before.State().SameForwarding(after.State())) {
				t.Fatal("a prefix edit changed the forwarding scope but not the gateway")
			}
		})
	}
}

func TestSelectedIPv6NeighborOutlivesDiscoverySource(t *testing.T) {
	local := networkstate.Address{IP: netip.MustParseAddr("2001:db8::1"), InterfaceIndex: 1, OnLinkPrefix: netip.MustParsePrefix("2001:db8::/64")}
	discovery := networkstate.Address{IP: netip.MustParseAddr("fe80::2%1"), InterfaceIndex: 1}
	state := networkstate.State{
		Addresses: []networkstate.Address{local, discovery},
		Routes:    []networkstate.Route{{Family: 6, InterfaceIndex: 1, Gateway: netip.MustParseAddr("fe80::1%1")}},
	}
	f := newDirectFixture(t, state)
	f.selectPeer("2001:db8::3")
	before := f.monitor.Current().State()
	state.Addresses = state.Addresses[:1]
	f.checkRedirect(t, state, true)
	after := f.monitor.Current().State()
	if !before.SameForwarding(after) || before.SameGatewayInputs(after) || before.RetainsSourceGateways(after, local.IP) {
		t.Fatal("the selected neighbor incorrectly vouched for the missing discovery source")
	}
}
