package nativepeer

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type testMonitor struct {
	mu       sync.Mutex
	observer networkstate.Observer
	state    networkstate.State
	err      error
}

func (m *testMonitor) Poll(_ context.Context, now time.Time) (networkstate.Snapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return networkstate.Snapshot{}, false, m.err
	}
	snapshot, changed := m.observer.Observe(m.state, now)
	return snapshot, changed, nil
}

type harness struct {
	native   *NativePeerConnectivity
	monitor  *testMonitor
	now      time.Time
	requests []pionpeer.AttemptConfig
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{now: time.Unix(100, 0), monitor: &testMonitor{state: networkstate.State{Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1}}}}}
	pool, _ := icepolicy.NewICEEndpointPool(nil)
	sockets := testSocketAuthority(t, 0)
	h.native = newTestConnectivity(t, Config{Admission: NewAdmission(AdmissionClock{}), Monitor: h.monitor, Sockets: sockets, Pool: func() icepolicy.ICEEndpointPool { return pool }, Now: func() time.Time { return h.now },
		Reachability: reachability.New(reachability.Config{Now: func() time.Time { return h.now }}),
		Connect: func(_ pion.Configuration, request pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
			h.requests = append(h.requests, request)
			return nil, errors.New("capture")
		},
	})
	t.Cleanup(func() { h.native.CloseSession([16]byte{1}); _ = sockets.Close() })
	return h
}
func request(sequence uint64) AttemptRequest {
	return AttemptRequest{ProtocolSessionID: [16]byte{1}, Binding: v2signal.Binding{PeerPathID: v2signal.PeerPathID{2}, AttemptID: v2signal.AttemptID{byte(sequence)}, AttemptSequence: sequence}}
}

// Capture alone never claims ICE. Admission and selected-pair tests need the
// same exclusive owner and synchronous close boundary as a real retry.
func (h *harness) startProvider(t *testing.T, req AttemptRequest) *pionpeer.Connection {
	t.Helper()
	h.native.config.Connect = func(base pion.Configuration, cfg pionpeer.AttemptConfig) (*pionpeer.Connection, error) {
		h.requests = append(h.requests, cfg)
		return pionpeer.NewPeerConnection(base, cfg)
	}
	pc, err := h.native.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc
}

func TestFreshAttemptsFreezeProfileAndReuseExactSocketWithinGeneration(t *testing.T) {
	h := newHarness(t)
	first := request(1)
	if _, err := h.native.NewPeerConnection(context.Background(), first); err == nil {
		t.Fatal("capture error lost")
	}
	_, _ = h.native.NewPeerConnection(context.Background(), request(2))
	a, b := h.requests[0], h.requests[1]
	if a.SocketLease != b.SocketLease || a.SocketLease.Endpoints()[0] != b.SocketLease.Endpoints()[0] || a.AttemptID == b.AttemptID {
		t.Fatal(a, b)
	}
	if a.ICEProfileID == "" || a.ProtocolSessionID != first.ProtocolSessionID || a.NetworkGenerationID != 1 || len(a.ICE.DiscoveryServers()) != 0 {
		t.Fatal(a)
	}
	changes, _ := h.native.SetDemand(first.ProtocolSessionID, first.Binding.PeerPathID, true)
	h.monitor.state.ResumeSequence++
	h.native.Maintain(context.Background())
	select {
	case change := <-changes:
		if change.NetworkGenerationID != 2 {
			t.Fatal(change)
		}
	default:
		t.Fatal("missing generation replacement")
	}
	_, _ = h.native.NewPeerConnection(context.Background(), request(3))
	c := h.requests[2]
	if c.SocketLease == a.SocketLease || c.NetworkGenerationID != 2 {
		t.Fatal("old socket snapshot revived")
	}
	if _, err := a.SocketLease.Retain(); err == nil {
		t.Fatal("retired socket could be retained")
	}
	h.native.ClosePath(first.ProtocolSessionID, first.Binding.PeerPathID)
	if h.native.Generation(first.ProtocolSessionID, first.Binding.PeerPathID) != 0 {
		t.Fatal("path retained")
	}
}
func controlBytes(t *testing.T, sequence uint64, kind protocolsession.PeerPathControlKind, hold time.Duration) []byte {
	t.Helper()
	control := protocolsession.PeerPathControl{PeerPathID: [16]byte{2}, NetworkGenerationID: [16]byte{3}, ControlSequence: sequence, Kind: kind}
	if kind != protocolsession.PeerPathRevoke {
		control.ValidFor = ControlLifetime
		control.HoldFor = hold
	}
	body, err := protocolsession.EncodePeerPathControl(control)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
func TestAuthenticatedIdleDemandAllowsSamePathReactivation(t *testing.T) {
	h := newHarness(t)
	session := [16]byte{1}
	pathID := v2signal.PeerPathID{2}
	key := pathKey{session, pathID}
	for index, hold := range []time.Duration{ControlLifetime, 0, ControlLifetime} {
		body := controlBytes(t, uint64(index+1), protocolsession.PeerPathDemand, hold)
		if _, ok := h.native.ApplyControl(session, body); !ok {
			t.Fatalf("demand transition %d rejected", index)
		}
		if h.native.Retired(session, pathID) || h.native.paths[key].content != (hold != 0) {
			t.Fatalf("content demand changed path lifetime at transition %d", index)
		}
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 4, protocolsession.PeerPathRevoke, 0)); !ok {
		t.Fatal("final revoke rejected")
	}
	if !h.native.Retired(session, pathID) {
		t.Fatal("final revoke did not retire path")
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 5, protocolsession.PeerPathDemand, ControlLifetime)); ok {
		t.Fatal("final retirement allowed path resurrection")
	}
}

func TestAuthenticatedDemandExpiresAndWatermarkPreventsResurrection(t *testing.T) {
	h := newHarness(t)
	session := [16]byte{1}
	key := pathKey{session, v2signal.PeerPathID{2}}
	demand := controlBytes(t, 1, protocolsession.PeerPathDemand, ControlLifetime)
	if _, ok := h.native.ApplyControl(session, demand); !ok {
		t.Fatal("demand rejected")
	}
	_, _ = h.native.NewPeerConnection(context.Background(), request(1))
	if !h.native.paths[key].content || len(h.requests[0].SocketLease.TCPEndpoints()) == 0 {
		t.Fatal("authenticated demand or passive TCP listener not prepared")
	}
	h.now = h.now.Add(ControlLifetime)
	h.native.Maintain(context.Background())
	if h.native.paths[key].content {
		t.Fatal("expired demand renewed mapping")
	}
	if _, ok := h.native.ApplyControl(session, demand); ok {
		t.Fatal("expired replay revived demand")
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 2, protocolsession.PeerPathRevoke, 0)); !ok {
		t.Fatal("revoke rejected")
	}
	notify(h.native.paths[key], Change{LocalNetworkChanged: true, NetworkGenerationID: 3})
	if change := <-h.native.paths[key].changes; !change.Retired {
		t.Fatal("network change replaced terminal retirement", change)
	}
	if _, ok := h.native.ApplyControl(session, controlBytes(t, 3, protocolsession.PeerPathMappingReady, 0)); ok {
		t.Fatal("late readiness revived revoked path")
	}
	if h.native.paths[key].content {
		t.Fatal("late mapping revived demand")
	}
	if _, ok := h.native.ApplyControl(session, []byte{0xff}); ok {
		t.Fatal("malformed control accepted")
	}
	body, err := h.native.Control(session, v2signal.PeerPathID{4}, protocolsession.PeerPathDemand, true)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := protocolsession.DecodePeerPathControl(body)
	if err != nil || decoded.ControlSequence != 1 || decoded.HoldFor != ControlLifetime {
		t.Fatal(decoded, err)
	}
}
func TestNativeDemandAdmissionBoundsAndMonitorFailure(t *testing.T) {
	h := newHarness(t)
	if _, err := h.native.SetDemand([16]byte{1}, v2signal.PeerPathID{}, true); err == nil {
		t.Fatal("zero path")
	}
	for i := 1; i <= MaximumPaths; i++ {
		_, err := h.native.SetDemand([16]byte{1}, v2signal.PeerPathID{byte(i)}, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.native.SetDemand([16]byte{1}, v2signal.PeerPathID{255}, true); err == nil {
		t.Fatal("capacity")
	}
	h.native.CloseSession([16]byte{1})
	if len(h.native.paths) != 0 {
		t.Fatal("session retained")
	}
	h.monitor.err = errors.New("snapshot unavailable")
	if _, err := h.native.NewPeerConnection(context.Background(), request(1)); err == nil {
		t.Fatal("monitor error swallowed")
	}
	h.monitor.err = nil
	var missingContext context.Context // Invalid caller input must not start a pionpeer.
	if _, err := h.native.NewPeerConnection(missingContext, request(1)); err == nil {
		t.Fatal("nil context")
	}
	if len(h.requests) != 0 {
		t.Fatal("invalid context allocated a provider")
	}
}
func TestSTUNSuccessSurvivesCandidateDeduplication(t *testing.T) {
	h := newHarness(t)
	h.native.config.Pool = icepolicy.DefaultPool
	_, _ = h.native.NewPeerConnection(t.Context(), request(1))
	emit := h.requests[0].Observe
	// The router advertised this mapping first. The successful probe has no second candidate to publish.
	emit(pionpeer.Event{At: h.now, Candidate: &pionpeer.CandidateFacts{Type: "srflx", Origin: "mapped"}})
	discovered := h.now.Add(time.Second)
	emit(pionpeer.Event{At: discovered, Milestone: pionpeer.HostSTUNDiscovered})
	emit(pionpeer.Event{At: discovered.Add(time.Second), Milestone: pionpeer.GatheringComplete})
	facts := h.native.facts.Snapshot()
	if len(facts.Endpoints) != 0 || len(facts.Profiles) != 1 || !facts.Profiles[0].ServerReflexiveProduced ||
		!facts.Profiles[0].ObservedAt.Equal(discovered) {
		t.Fatal(facts)
	}
}

func TestNotifyCoalescesOrthogonalChangesWithoutLoss(t *testing.T) {
	retry := Change{LocalNetworkChanged: true, NetworkGenerationID: 1, RetrySource: netip.MustParseAddr("2001:db8::1")}
	for _, tc := range []struct {
		name    string
		pending Change
		next    Change
		want    Change
	}{
		{
			name:    "new exit preserves the retained allocation's pending mapping",
			pending: Change{LocalMappingReady: true, NetworkGenerationID: 1},
			next:    retry,
			want:    Change{LocalNetworkChanged: true, NetworkGenerationID: 1, RetrySource: retry.RetrySource, LocalMappingReady: true},
		},
		{
			name:    "replacement supersedes an unread warm retry",
			pending: retry,
			next:    Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			want:    Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
		},
		{
			name:    "remote mapping ready does not drop remote network change",
			pending: Change{RemoteNetworkChanged: true},
			next:    Change{RemoteMappingReady: true},
			want:    Change{RemoteNetworkChanged: true, RemoteMappingReady: true},
		},
		{
			name:    "local mapping ready does not drop remote network change",
			pending: Change{RemoteNetworkChanged: true},
			next:    Change{LocalMappingReady: true, NetworkGenerationID: 1},
			want:    Change{RemoteNetworkChanged: true, LocalMappingReady: true, NetworkGenerationID: 1},
		},
		{
			name:    "remote network change preserves unread local mapping ready",
			pending: Change{LocalMappingReady: true, NetworkGenerationID: 1},
			next:    Change{RemoteNetworkChanged: true},
			want:    Change{LocalMappingReady: true, RemoteNetworkChanged: true, NetworkGenerationID: 1},
		},
		{
			name:    "remote mapping ready does not overwrite local network change or echo locally",
			pending: Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			next:    Change{RemoteMappingReady: true},
			want:    Change{LocalNetworkChanged: true, RemoteMappingReady: true, NetworkGenerationID: 2},
		},
		{
			name:    "local network change supersedes unread prior-generation local mapping",
			pending: Change{LocalMappingReady: true, NetworkGenerationID: 1},
			next:    Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			want:    Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
		},
		{
			name:    "same-generation local mapping survives after local network change",
			pending: Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			next:    Change{LocalMappingReady: true, NetworkGenerationID: 2},
			want:    Change{LocalNetworkChanged: true, LocalMappingReady: true, NetworkGenerationID: 2},
		},
		{
			name:    "stale prior-generation local mapping is dropped against newer local generation",
			pending: Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
			next:    Change{LocalMappingReady: true, NetworkGenerationID: 1},
			want:    Change{LocalNetworkChanged: true, NetworkGenerationID: 2},
		},
		{
			name:    "remote network change supersedes unread remote mapping from old network",
			pending: Change{RemoteMappingReady: true},
			next:    Change{RemoteNetworkChanged: true},
			want:    Change{RemoteNetworkChanged: true},
		},
		{
			name:    "pending retirement stays terminal across subsequent events",
			pending: Change{Retired: true, NetworkGenerationID: 1},
			next:    Change{LocalNetworkChanged: true, LocalMappingReady: true, NetworkGenerationID: 3},
			want:    Change{Retired: true, NetworkGenerationID: 3},
		},
		{
			name:    "incoming retirement supersedes pending non-terminal notices",
			pending: Change{LocalNetworkChanged: true, LocalMappingReady: true, RemoteNetworkChanged: true, NetworkGenerationID: 2},
			next:    Change{Retired: true},
			want:    Change{Retired: true, NetworkGenerationID: 2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := &pathResources{changes: make(chan Change, 1)}
			notify(path, tc.pending)
			notify(path, tc.next)
			got := <-path.changes
			if got != tc.want {
				t.Fatalf("coalesced change = %+v, want %+v", got, tc.want)
			}
		})
	}
}
