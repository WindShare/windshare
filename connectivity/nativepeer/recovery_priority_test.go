package nativepeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func startAdmittedPath(t *testing.T, n *NativePeerConnectivity, session, path byte, purpose v2signal.ConnectionPurpose) *pionpeer.Connection {
	t.Helper()
	req := attemptFor(session)
	req.Binding.PeerPathID = v2signal.PeerPathID{path}
	req.Binding.Purpose = purpose
	pc, err := n.NewPeerConnection(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	return pc
}

func TestYieldSkipsTheLastDirectPathEvenWhenItStartedAsExploration(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 5)
	first := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	sole := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	base := startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 2, 2, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 3, 1, v2signal.InitialConnectivity)
	// The sender can retain the old lease for a retry after its provider exits.
	// A new ICE owner on those same ports has not been admitted yet.
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{1}
	retry.Binding.Purpose = v2signal.Recovery
	replacement, err := n.NewPeerConnection(t.Context(), retry)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	n.mu.Lock()
	covered := n.hasOtherDirectLocked(pathKey{retry.ProtocolSessionID, v2signal.PeerPathID{2}})
	n.mu.Unlock()
	if covered {
		t.Fatal("the new ICE claim inherited its predecessor's admission")
	}
	incoming := actualResult(t, queuedActual(t, n, 4, t.Context()))
	if incoming.err != nil {
		t.Fatal(incoming.err)
	}
	defer incoming.peer.Close()
	if sole.ConnectionState() == pion.PeerConnectionStateClosed || base.ConnectionState() == pion.PeerConnectionStateClosed ||
		extra.ConnectionState() != pion.PeerConnectionStateClosed {
		t.Fatalf("sole=%v base=%v extra=%v", sole.ConnectionState(), base.ConnectionState(), extra.ConnectionState())
	}
}

func TestSamePathRecoveryReclaimsSpareWhilePreviousProviderStillOpen(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 3)
	base := startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 2, 2, v2signal.ThroughputExploration)
	previous := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)

	// The receiver can lose its only direct path before the sender releases ICE.
	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{1}
	retry.Binding.Purpose = v2signal.Recovery
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	replacement, err := n.NewPeerConnection(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if previous.ConnectionState() == pion.PeerConnectionStateClosed || base.ConnectionState() == pion.PeerConnectionStateClosed ||
		extra.ConnectionState() != pion.PeerConnectionStateClosed {
		t.Fatalf("previous=%v base=%v extra=%v", previous.ConnectionState(), base.ConnectionState(), extra.ConnectionState())
	}
}

func TestCoveredReceiverCannotDisplaceAnotherDirectPath(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 3)
	startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	req := attemptFor(2)
	req.Binding.Purpose = v2signal.Recovery
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan admissionResult, 1)
	go func() {
		pc, err := n.NewPeerConnection(ctx, req)
		done <- admissionResult{pc, err}
	}()
	awaitSocketWait(t, n, 2)
	// Losing the alternative must wake the blocked receiver even though
	// none of the physical sockets has been released yet.
	lost := attemptFor(2)
	lost.Binding.PeerPathID = v2signal.PeerPathID{1}
	n.SetAdmitted(lost.ProtocolSessionID, lost.Binding, false)
	result := actualResult(t, done)
	if result.err != nil {
		t.Fatal(result.err)
	}
	defer result.peer.Close()
	if extra.ConnectionState() != pion.PeerConnectionStateClosed {
		t.Fatal("uncovered receiver could not reclaim spare capacity")
	}
}

func TestWarmRetryWithAnotherDirectPathKeepsNextReceiverOpportunity(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	// Four paths of 13 addresses with one failed bind leave precisely 13
	// slots for the next receiver. Filling the hole would force a teardown.
	const addresses = 13
	state := &n.config.Monitor.(*testMonitor).state
	for i := 2; i <= addresses; i++ {
		state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: i, IP: netip.AddrFrom4([4]byte{192, 0, 2, byte(i)})})
	}
	config := testSocketConfig(0)
	listen := config.ListenPacket
	fail := true
	config.ListenPacket = func(network, addr string) (net.PacketConn, error) {
		if fail {
			fail = false
			return nil, errors.New("temporary bind failure")
		}
		return listen(network, addr)
	}
	n.config.Sockets = socketauthority.New(config)
	base := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	sole := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 2, 2, v2signal.ThroughputExploration)
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{1}
	retry.Binding.Purpose = v2signal.Recovery
	p, err := n.PrepareAttempt(t.Context(), retry)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := p.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if got := len(p.path.lease.PrimaryAddresses()); got != addresses-1 {
		t.Fatalf("covered retry consumed reserved headroom: %d addresses", got)
	}
	next, err := n.PrepareAttemptWithin(t.Context(), attemptFor(3), 0)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
	if sole.ConnectionState() == pion.PeerConnectionStateClosed || extra.ConnectionState() == pion.PeerConnectionStateClosed {
		t.Fatal("candidate recovery displaced an existing provider")
	}
}
