package nativepeer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/socketauthority"
)

func awaitSocketWait(t *testing.T, n *NativePeerConnectivity, session byte) AdmissionFacts {
	t.Helper()
	for {
		facts := admissionEvent(t, n, AdmissionQueued, session)
		if facts.SocketCapacity != nil {
			return facts
		}
	}
}

func TestSocketAdmissionWaitsWithoutSpendingAttemptsAndWakesOnPhysicalRelease(t *testing.T) {
	gate, _, makeNative := newAdmissionFixture(t, 0)
	n, independent := makeNative(), makeNative()
	n.config.Sockets = testSocketAuthority(t, 1)
	first := startActual(t, n, 1)
	defer first.Close()
	n.SetAdmitted(attemptFor(1).ProtocolSessionID, attemptFor(1).Binding, true)
	pending := queuedActual(t, n, 2, t.Context())
	facts := awaitSocketWait(t, n, 2)
	if facts.SocketCapacity.Used != 1 || facts.SocketCapacity.Requested != 1 || facts.Active != 0 || facts.StartsRemaining != StartsPerWindow-1 {
		t.Fatal("socket waiting spent a process attempt", facts)
	}
	facts.SocketCapacity.Limit = 99
	gate.mu.Lock()
	capacity := gate.queue[0].capacity.Limit
	gate.mu.Unlock()
	if capacity != 1 {
		t.Fatal("observer changed admission state", capacity)
	}
	// A full sender must not stall a different native owner's usable sockets.
	other := startActual(t, independent, 3)
	defer other.Close()
	select {
	case <-pending:
		t.Fatal("full socket pool started a provider")
	default:
	}
	n.CloseSession(attemptFor(1).ProtocolSessionID)
	second := actualResult(t, pending)
	if second.err != nil {
		t.Fatal(second.err)
	}
	defer second.peer.Close()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.starts != StartsPerWindow-3 {
		t.Fatal("wait consumed starts", gate.starts)
	}
}

func TestSocketWaitCancellationDeadlineAndRetirementDoNotLeakReservations(t *testing.T) {
	for _, finish := range []string{"cancel", "deadline", "close", "network"} {
		t.Run(finish, func(t *testing.T) {
			gate, _, makeNative := newAdmissionFixture(t, 0)
			n := makeNative()
			n.config.Sockets = testSocketAuthority(t, 1)
			first := startActual(t, n, 1)
			defer first.Close()
			n.SetAdmitted(attemptFor(1).ProtocolSessionID, attemptFor(1).Binding, true)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(context.Canceled)
			pending := queuedActual(t, n, 2, ctx)
			awaitSocketWait(t, n, 2)
			switch finish {
			case "cancel":
				cancel(context.Canceled)
			case "deadline":
				cancel(context.DeadlineExceeded)
			case "close":
				n.CloseSession(attemptFor(2).ProtocolSessionID)
			case "network":
				n.config.Monitor.(*testMonitor).state.ResumeSequence++
				n.Maintain(t.Context())
			}
			result := actualResult(t, pending)
			if result.err == nil {
				t.Fatal("canceled wait allocated a provider")
			}
			if finish == "deadline" && (!errors.Is(result.err, socketauthority.ErrCapacity) || !errors.Is(result.err, context.DeadlineExceeded)) {
				t.Fatal(result.err)
			}
			gate.mu.Lock()
			defer gate.mu.Unlock()
			if len(gate.queue) != 0 || gate.starts != StartsPerWindow-1 {
				t.Fatal("canceled wait charged a start")
			}
		})
	}
}

func TestAbandonedSocketPreparationReturnsReservation(t *testing.T) {
	_, clock, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 1)
	prepared, err := n.PrepareAttempt(t.Context(), attemptFor(1))
	if err != nil {
		t.Fatal(err)
	}
	pending := queuedActual(t, n, 2, t.Context())
	if facts := awaitSocketWait(t, n, 2); facts.SocketCapacity.Reserved != 1 || facts.SocketCapacity.Used != 0 {
		t.Fatal(facts)
	}
	clock.advance(time.Second)
	prepared.Close()
	result := actualResult(t, pending)
	if result.err != nil {
		t.Fatal(result.err)
	}
	_ = result.peer.Close()
}

func TestNetworkReplacementReleasesOldPathDemandBeforeReservingNewSockets(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 1)
	first := startActual(t, n, 1)
	_ = first.Close()
	n.config.Monitor.(*testMonitor).state.ResumeSequence++
	n.Maintain(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	next := attemptFor(1)
	next.Binding.AttemptSequence++
	second, err := n.NewPeerConnection(ctx, next)
	if err != nil {
		t.Fatal("old demand blocked its own replacement", err)
	}
	_ = second.Close()
}

func TestSamePathRecoveryWhilePriorConnectionActiveAllocatesFreshLeaseAndPreservesSerializedReuse(t *testing.T) {
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	n.config.Sockets = testSocketAuthority(t, 2)

	req1 := attemptFor(1)
	conn1, err := n.NewPeerConnection(t.Context(), req1)
	if err != nil {
		t.Fatalf("first connection: %v", err)
	}
	defer conn1.Close()
	n.SetAdmitted(req1.ProtocolSessionID, req1.Binding, true)

	key := pathKey{req1.ProtocolSessionID, req1.Binding.PeerPathID}
	n.mu.Lock()
	lease1 := n.paths[key].lease
	n.mu.Unlock()
	if lease1 == nil {
		t.Fatal("first connection installed no path lease")
	}

	// While conn1 still holds its socket lease as iceActive on the same network
	// generation, a recovery attempt on the same PeerPathID must allocate an
	// isolated replacement lease and clear direct admission for mapping demand.
	req2 := req1
	req2.Binding.AttemptID[0]++
	req2.Binding.AttemptSequence++
	conn2, err := n.NewPeerConnection(t.Context(), req2)
	if err != nil {
		t.Fatalf("recovery connection while prior active: %v", err)
	}
	n.mu.Lock()
	path := n.paths[key]
	lease2 := path.lease
	directAfterReplacement := path.connected()
	n.mu.Unlock()
	if lease2 == nil || lease1.SameAllocation(lease2) {
		t.Fatal("recovery did not install an isolated replacement lease")
	}
	if directAfterReplacement {
		t.Fatal("replacement lease kept stale direct=true demand state")
	}

	// Once conn2 closes without overlapping another owner, a serialized retry
	// must reuse lease2's warm local endpoints even while conn1 is still open.
	if err := conn2.Close(); err != nil {
		t.Fatal(err)
	}
	req3 := req2
	req3.Binding.AttemptID[0]++
	req3.Binding.AttemptSequence++
	conn3, err := n.NewPeerConnection(t.Context(), req3)
	if err != nil {
		t.Fatalf("serialized retry after replacement closed: %v", err)
	}
	defer conn3.Close()
	n.mu.Lock()
	lease3 := n.paths[key].lease
	n.mu.Unlock()
	if !lease2.SameAllocation(lease3) {
		t.Fatal("serialized retry failed to reuse unclaimed replacement lease")
	}
	n.SetAdmitted(req3.ProtocolSessionID, req3.Binding, true)
	if err := conn1.Close(); err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.paths[key].connected() {
		t.Fatal("late close of the displaced provider revoked the new admission")
	}
}
