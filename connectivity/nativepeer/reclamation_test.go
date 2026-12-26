package nativepeer

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
)

func queuedRecovery(t *testing.T, n *NativePeerConnectivity, ctx context.Context, req AttemptRequest) <-chan admissionResult {
	t.Helper()
	result := make(chan admissionResult, 1)
	go func() {
		pc, err := n.NewPeerConnection(ctx, req)
		result <- admissionResult{pc, err}
	}()
	awaitSocketWait(t, n, req.ProtocolSessionID[0])
	return result
}

func TestQueuedRecoveryStopsCoveringTheSurvivingDirectPath(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 3)
	old := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	last := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{1}
	retry.Binding.Purpose = v2signal.Recovery
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pending := queuedRecovery(t, n, ctx, retry)
	check := func() {
		t.Helper()
		n.mu.Lock()
		defer n.mu.Unlock()
		// A third party must reach the same decision as the recovering peer.
		if len(n.planYieldLocked(nil, 1, true)) != 0 || closedProvider(old) || closedProvider(last) {
			t.Fatal("retained ICE was treated as a backup for the sole surviving direct path")
		}
	}
	check()
	cancel()
	if result := actualResult(t, pending); !errors.Is(result.err, context.Canceled) {
		t.Fatal("unexpected recovery result", result.err)
	}
	first := attemptFor(1)
	first.Binding.PeerPathID = retry.Binding.PeerPathID
	n.SetAdmitted(first.ProtocolSessionID, first.Binding, true)
	check()

	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	retry.Binding.AttemptSequence++
	retry.Binding.AttemptID[0]++
	pc, err := n.NewPeerConnection(t.Context(), retry)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(retry.ProtocolSessionID, retry.Binding, true)
	next := actualResult(t, queuedActual(t, n, 3, t.Context()))
	if next.err != nil {
		t.Fatal(next.err)
	}
	defer next.peer.Close()
	if !closedProvider(last) || closedProvider(pc) {
		t.Fatal("the newly admitted replacement did not restore coverage")
	}
}

func TestThroughputRetryDoesNotBackAnotherAccelerator(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 4)
	base := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	old := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	last := startAdmittedPath(t, n, 1, 3, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	// An optional retry can be denied immediately. The receiver's prior
	// loss still rules out using this path to justify a different retirement.
	retry := request(2)
	retry.Binding.Purpose = v2signal.ThroughputExploration
	if p, err := n.PrepareAttempt(t.Context(), retry); !errors.Is(err, socketauthority.ErrCapacity) {
		p.Close()
		t.Fatal("expected capacity denial", err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.planYieldLocked(nil, 1, true)) != 0 || closedProvider(old) || closedProvider(last) {
		t.Fatal("a superseded accelerator or its only surviving sibling was eligible for retirement")
	}
}

func TestReclaimedCapacityBelongsToTheUncoveredWaiter(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 5)
	startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
	last := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
	base := startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
	extra := startAdmittedPath(t, n, 2, 2, v2signal.ThroughputExploration)
	startAdmittedPath(t, n, 3, 1, v2signal.InitialConnectivity)
	retry := request(2)
	retry.Binding.PeerPathID = v2signal.PeerPathID{1}
	retry.Binding.Purpose = v2signal.Recovery
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	earlier := queuedRecovery(t, n, ctx, retry)
	newcomer := queuedActual(t, n, 4, t.Context())
	select {
	case got := <-earlier:
		t.Fatalf("covered recovery took the newer waiter's release: %v", got.err)
	case got := <-newcomer:
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer got.peer.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("uncovered waiter stalled")
	}
	if closedProvider(last) || closedProvider(base) || !closedProvider(extra) {
		t.Fatal("expected only the second session's redundant path to yield")
	}
	cancel()
	if got := actualResult(t, earlier); !errors.Is(got.err, context.Canceled) {
		t.Fatal("unexpected recovery result", got.err)
	}
}

func TestYieldPlanUsesBoundSocketsAndPreservesOneDirectPerSession(t *testing.T) {
	for _, mode := range []string{"insufficient", "one large", "two small", "both optional"} {
		t.Run(mode, func(t *testing.T) {
			_, _, makeNative := newAdmissionFixture(t, 0)
			n := makeNative()
			state := &n.config.Monitor.(*testMonitor).state
			second := netip.MustParseAddr("192.0.2.2")
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 2, IP: second})
			cfg := testSocketConfig(7)
			listen := cfg.ListenPacket
			partial := false
			cfg.ListenPacket = func(network, address string) (net.PacketConn, error) {
				if partial && netip.MustParseAddrPort(address).Addr() == second {
					return nil, net.ErrClosed
				}
				return listen(network, address)
			}
			n.config.Sockets = socketauthority.New(cfg)
			base := startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
			partial = true
			small := startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
			// Keep the shortage fixed at two slots while varying how
			// many of the bound sockets can be safely recovered.
			switch mode {
			case "insufficient":
				partial = false
				startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
			case "one large":
				partial = false
				startAdmittedPath(t, n, 1, 3, v2signal.ThroughputExploration)
			default:
				startAdmittedPath(t, n, 1, 3, v2signal.ThroughputExploration)
				startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
			}
			partial = false
			startAdmittedPath(t, n, 4, 1, v2signal.InitialConnectivity)
			if mode == "both optional" {
				// The two accelerators now back each other. Only one may yield.
				if err := base.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "both optional" || mode == "insufficient" {
				n.mu.Lock()
				defer n.mu.Unlock()
				if len(n.planYieldLocked(nil, 2, true)) != 0 || closedProvider(small) {
					t.Fatal("a partial or unsafe release cannot fund this attempt")
				}
				return
			}
			got := actualResult(t, queuedActual(t, n, 5, t.Context()))
			if got.err != nil {
				t.Fatal(got.err)
			}
			defer got.peer.Close()
			if closedProvider(base) || closedProvider(small) != (mode == "two small") {
				t.Fatal("retired more paths than the physical shortage required")
			}
		})
	}
}

func TestCanceledTransferReturnsCapacityBeforeDonorFinishes(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "network"} {
		t.Run(mode, func(t *testing.T) {
			gate, clock, makeNative := newAdmissionFixture(t, 0)
			n := makeNative()
			n.config.Sockets = testSocketAuthority(t, 3)
			startAdmittedPath(t, n, 1, 1, v2signal.InitialConnectivity)
			startAdmittedPath(t, n, 1, 2, v2signal.ThroughputExploration)
			startAdmittedPath(t, n, 2, 1, v2signal.InitialConnectivity)
			// Hold the final lease independently so the provider can stop
			// without completing the physical capacity transfer.
			n.mu.Lock()
			path := n.paths[pathKey{[16]byte{1}, v2signal.PeerPathID{2}}]
			hold, err := path.lease.Retain()
			stopped := path.provider.done
			n.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pending := queuedActual(t, n, 3, ctx)
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("transfer did not start")
			}
			switch mode {
			case "cancel":
				cancel()
			case "timeout":
				clock.advance(QueueBudget)
			case "network":
				n.config.Monitor.(*testMonitor).state.ResumeSequence++
				n.Maintain(t.Context())
			}
			got := actualResult(t, pending)
			if got.err == nil || mode == "timeout" && !errors.Is(got.err, context.DeadlineExceeded) {
				t.Fatal("unexpected interrupted transfer result", got.err)
			}
			gate.mu.Lock()
			idle := gate.active == 0 && len(gate.queue) == 0
			gate.mu.Unlock()
			if !idle {
				t.Fatal("abandoned transfer retained an admission")
			}
			if err := hold.Close(); err != nil {
				t.Fatal(err)
			}
			fresh, err := n.PrepareAttemptWithin(t.Context(), attemptFor(4), 0)
			if err != nil {
				t.Fatal("released capacity was not returned", err)
			}
			fresh.Close()
		})
	}
}
