package networkstate_test

import (
	"context"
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

type routeSource struct{ state networkstate.State }

func (s *routeSource) Snapshot(context.Context) (networkstate.State, error) { return s.state, nil }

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
	source := &routeSource{state: state}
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
