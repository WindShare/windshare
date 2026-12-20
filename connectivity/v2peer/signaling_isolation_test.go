package v2peer

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/turnsession"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
)

type blockedCandidateSession struct {
	*testPeerSession
	started    chan struct{}
	canceled   chan struct{}
	release    chan struct{}
	candidates chan []byte
}

func (session *blockedCandidateSession) SendPeerControl(
	ctx context.Context,
	op protocolsession.Operation,
	kind protocolsession.MessageKind,
	body []byte,
) (protocolsession.OperationDisposition, error) {
	if kind == protocolsession.MessagePeerCandidate {
		if session.candidates != nil {
			session.candidates <- body
		}
		if session.started != nil {
			select {
			case <-session.started:
			default:
				close(session.started)
			}
			select {
			case <-ctx.Done():
				if session.canceled != nil {
					select {
					case <-session.canceled:
					default:
						close(session.canceled)
					}
				}
				return protocolsession.OperationDrop, context.Cause(ctx)
			case <-session.release:
			}
		}
	}
	return session.testPeerSession.SendPeerControl(ctx, op, kind, body)
}

type blockedCandidateOperation struct {
	*receiverTestOperation
	sendCalls atomic.Int32
	started   chan struct{}
	canceled  chan struct{}
	release   chan struct{}
}

func (operation *blockedCandidateOperation) SendCandidate(ctx context.Context, body []byte) (protocolsession.OperationDisposition, error) {
	operation.sendCalls.Add(1)
	select {
	case <-operation.started:
	default:
		close(operation.started)
	}
	select {
	case <-ctx.Done():
		if operation.canceled != nil {
			select {
			case <-operation.canceled:
			default:
				close(operation.canceled)
			}
		}
		return protocolsession.OperationDrop, context.Cause(ctx)
	case <-operation.release:
		return operation.receiverTestOperation.SendCandidate(ctx, body)
	}
}

func TestSupplementalCandidatesDeliveredBeforeChannelOpenAndStoppedAfterOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var operation *blockedCandidateOperation
		h := newReceiverHarness(t, func(_ *ReceiverFactoryConfig, signaling *receiverTestSignaling) {
			operation = &blockedCandidateOperation{
				receiverTestOperation: signaling.operation.(*receiverTestOperation),
				started:               make(chan struct{}), release: make(chan struct{}),
			}
			signaling.open = func(context.Context, ReceiverSignalingOperationBinding, []byte) (ReceiverSignalingOperation, error) {
				return operation, nil
			}
		})
		defer h.attempt.Close()
		h.answer(t)
		host := pion.ICECandidate{Foundation: "1", Priority: 1, Address: "10.0.0.8", Port: 43000,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1}
		h.peer.emitCandidate(&host)
		receiveTest(t, operation.started)
		// Emit a late gateway-mapped supplemental candidate while the initial host send is in flight.
		mapped := pion.ICECandidate{Foundation: "2", Priority: 2, Address: "203.0.113.10", Port: 54321,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1,
			RelatedAddress: "10.0.0.8", RelatedPort: 43000}
		h.peer.emitSupplementalCandidate(&mapped, true)
		close(operation.release)
		synctest.Wait()
		if got := operation.sendCalls.Load(); got != 2 {
			t.Fatalf("expected both host and supplemental mapped candidate to be sent before Open, got %d calls", got)
		}
		h.openAndAwaitLane(t)
		// After DataChannel Open, local candidate emission is stopped cleanly.
		afterOpen := mapped
		afterOpen.Port++
		h.peer.emitSupplementalCandidate(&afterOpen, true)
		synctest.Wait()
		if got := operation.sendCalls.Load(); got != 2 {
			t.Fatalf("supplemental candidate sent after DataChannel Open: %d calls", got)
		}
		_ = h.admittedOwner.Close()
	})
}

func TestReceiverAdmissionProgressesWhileCandidateSendIsBlocked(t *testing.T) {
	synctest.Test(t, testReceiverAdmissionProgressesWhileCandidateSendIsBlocked)
}

func testReceiverAdmissionProgressesWhileCandidateSendIsBlocked(t *testing.T) {
	var operation *blockedCandidateOperation
	harness := newReceiverHarness(t, func(config *ReceiverFactoryConfig, signaling *receiverTestSignaling) {
		operation = &blockedCandidateOperation{
			receiverTestOperation: signaling.operation.(*receiverTestOperation),
			started:               make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{}),
		}
		signaling.open = func(context.Context, ReceiverSignalingOperationBinding, []byte) (ReceiverSignalingOperation, error) {
			return operation, nil
		}
	})
	t.Cleanup(func() {
		close(operation.release)
		_ = harness.attempt.Close()
		if harness.admittedOwner != nil {
			_ = harness.admittedOwner.Close()
		}
	})
	harness.answer(t)
	harness.peer.emitCandidate(&pion.ICECandidate{
		Foundation: "1", Priority: 1, Address: "10.0.0.8", Port: 43000,
		Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
	})
	receiveTest(t, operation.started)
	harness.openAndAwaitLane(t)
	receiveTest(t, operation.canceled)
	harness.peer.emitCandidate(&pion.ICECandidate{
		Foundation: "2", Priority: 1, Address: "10.0.0.9", Port: 43001,
		Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
	})
	synctest.Wait()
	if got := operation.sendCalls.Load(); got != 1 {
		t.Fatalf("post-open local candidate invoked SendCandidate: calls = %d, want 1", got)
	}
}

func TestSenderAdmissionProgressesWhileCandidateSendIsBlocked(t *testing.T) {
	synctest.Test(t, testSenderAdmissionProgressesWhileCandidateSendIsBlocked)
}

func testSenderAdmissionProgressesWhileCandidateSendIsBlocked(t *testing.T) {
	peer := newTestPeerConnection()
	channel := newTestPeerChannel()
	session := &blockedCandidateSession{
		testPeerSession: newTestPeerSession(131),
		started:         make(chan struct{}),
		canceled:        make(chan struct{}),
		release:         make(chan struct{}),
		candidates:      make(chan []byte, 4),
	}
	factory := mustTestFactory(t, Config{
		PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
			return peer, nil
		}),
		DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
			return channel, nil
		}),
	})
	attempt := newPeerAttempt(peerAttemptConfig{
		factory: factory, session: session, operation: testPeerOperation(testOperationID(132)),
		offer:  v2signal.Offer{Binding: testBinding(133), SDP: "v=0\r\ns=receiver\r\n"},
		onDone: func(*peerAttempt, error) {},
	})
	var work sync.WaitGroup
	work.Add(1)
	attempt.start(context.Background(), &work, turnsession.OfferGrant{})
	t.Cleanup(func() {
		close(session.release)
		attempt.stop(context.Canceled)
		_ = channel.Close()
		receiveTest(t, attempt.done)
		work.Wait()
		select {
		case owner := <-session.ownedAdmissions:
			_ = owner.Close()
		default:
		}
	})
	receiveTest(t, session.controls)
	peer.emitCandidate(&pion.ICECandidate{
		Foundation: "1", Priority: 1, Address: "10.0.0.8", Port: 43000,
		Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
	})
	receiveTest(t, session.started)
	receiveTest(t, session.candidates)
	// DataChannel Open must cancel in-flight local candidate trickle and drop
	// any subsequent local candidates so they cannot crowd lane admission.
	peer.emitDataChannel(&pion.DataChannel{})
	receiveTest(t, session.canceled)
	if admitted := receiveTest(t, session.admissions); admitted != channel {
		t.Fatal("admission did not receive the open direct channel")
	}
	receiveTest(t, attempt.done)
	if !attempt.admitted() {
		t.Fatal("sender attempt exited without recording admission")
	}
	peer.emitCandidate(&pion.ICECandidate{
		Foundation: "2", Priority: 1, Address: "10.0.0.9", Port: 43001,
		Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
	})
	synctest.Wait()
	select {
	case body := <-session.candidates:
		t.Fatalf("unexpected post-open local candidate sent over relay: %d bytes", len(body))
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), peerTestTimeout)
	defer cancel()
	if err := attempt.retireSignaling(ctx); err != nil {
		t.Fatalf("signaling retirement waited on the blocked candidate: %v", err)
	}
	if channel.State() != framechannel.Open {
		t.Fatal("retiring blocked signaling closed the admitted channel")
	}
}

func TestSenderSupplementalCandidatesDeliveredBeforeOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		session := newTestPeerSession(141)
		factory := mustTestFactory(t, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		attempt := newPeerAttempt(peerAttemptConfig{
			factory: factory, session: session, operation: testPeerOperation(testOperationID(142)),
			offer:  v2signal.Offer{Binding: testBinding(143), SDP: "v=0\r\ns=receiver\r\n"},
			onDone: func(*peerAttempt, error) {},
		})
		var work sync.WaitGroup
		work.Add(1)
		attempt.start(context.Background(), &work, turnsession.OfferGrant{})
		t.Cleanup(func() {
			attempt.stop(context.Canceled)
			_ = channel.Close()
			receiveTest(t, attempt.done)
			work.Wait()
			select {
			case owner := <-session.ownedAdmissions:
				_ = owner.Close()
			default:
			}
		})
		// Drain initial answer.
		receiveTest(t, session.controls)
		mapped := pion.ICECandidate{
			Foundation: "2", Priority: 2, Address: "203.0.113.10", Port: 54321,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1,
			RelatedAddress: "10.0.0.8", RelatedPort: 43000,
		}
		peer.emitSupplementalCandidate(&mapped, true)
		control := receiveTest(t, session.controls)
		if control.kind != protocolsession.MessagePeerCandidate {
			t.Fatalf("expected MessagePeerCandidate, got %v", control.kind)
		}
		decoded, err := v2signal.DecodeCandidate(control.body)
		if err != nil || decoded.Candidate != mapped.ToJSON().Candidate {
			t.Fatalf("unexpected supplemental candidate body: %+v err=%v", decoded, err)
		}
		peer.emitDataChannel(&pion.DataChannel{})
		receiveTest(t, session.admissions)
		receiveTest(t, attempt.done)
	})
}

type uncertainCandidateOperation struct {
	*receiverTestOperation
	err       error
	sendCalls atomic.Int32
}

func (operation *uncertainCandidateOperation) SendCandidate(
	context.Context,
	[]byte,
) (protocolsession.OperationDisposition, error) {
	operation.sendCalls.Add(1)
	// Mirrors sessioncore.Requests.SendContinuation on uncertain delivery:
	// the continuation remains retained (OperationDeliver) alongside a non-nil error.
	return protocolsession.OperationDeliver, operation.err
}

func TestReceiverFailsFastOnUncertainCandidateDeliveryBeforeOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		uncertainErr := protocolsession.MarkSendUncertain(errors.New("lane transport failed mid-write"))
		var operation *uncertainCandidateOperation
		harness := newReceiverHarness(t, func(_ *ReceiverFactoryConfig, signaling *receiverTestSignaling) {
			operation = &uncertainCandidateOperation{
				receiverTestOperation: signaling.operation.(*receiverTestOperation),
				err:                   uncertainErr,
			}
			signaling.open = func(context.Context, ReceiverSignalingOperationBinding, []byte) (ReceiverSignalingOperation, error) {
				return operation, nil
			}
		})
		t.Cleanup(func() {
			_ = harness.attempt.Close()
		})

		harness.answer(t)
		harness.peer.emitCandidate(&pion.ICECandidate{
			Foundation: "1", Priority: 1, Address: "10.0.0.8", Port: 43000,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
		})
		synctest.Wait()

		select {
		case <-harness.attempt.Done():
		default:
			t.Fatal("receiver attempt stalled after uncertain SendCandidate failure before Open")
		}
		if err := harness.attempt.Err(); !errors.Is(err, uncertainErr) {
			t.Fatalf("receiver attempt err = %v, want %v", err, uncertainErr)
		}
		if got := operation.sendCalls.Load(); got != 1 {
			t.Fatalf("SendCandidate calls = %d, want 1", got)
		}
	})
}

type uncertainCancelCandidateSession struct {
	*testPeerSession
	started          chan struct{}
	canceled         chan struct{}
	releaseAdmission chan struct{}
}

func (session *uncertainCancelCandidateSession) AdmitPeerChannel(
	ctx context.Context,
	channel protocolsession.FrameChannel,
	control sendersession.PeerAdmissionControl,
) (sendersession.PeerAdmissionResult, error) {
	select {
	case <-session.releaseAdmission:
	case <-ctx.Done():
		_ = channel.Close()
		return sendersession.PeerAdmissionResult{
			Disposition:      sendersession.PeerAdmissionSilentClose,
			ResponseDelivery: sendersession.PeerResponseNotAttempted,
			LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
		}, ctx.Err()
	}
	return session.testPeerSession.AdmitPeerChannel(ctx, channel, control)
}

func (session *uncertainCancelCandidateSession) SendPeerControl(
	ctx context.Context,
	op protocolsession.Operation,
	kind protocolsession.MessageKind,
	body []byte,
) (protocolsession.OperationDisposition, error) {
	if kind == protocolsession.MessagePeerCandidate {
		select {
		case <-session.started:
		default:
			close(session.started)
		}
		<-ctx.Done()
		select {
		case <-session.canceled:
		default:
			close(session.canceled)
		}
		return protocolsession.OperationDeliver, protocolsession.MarkSendUncertain(context.Cause(ctx))
	}
	return session.testPeerSession.SendPeerControl(ctx, op, kind, body)
}

func TestSenderUncertainCandidateCancelAfterOpenDoesNotCountAsEmitted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		session := &uncertainCancelCandidateSession{
			testPeerSession:  newTestPeerSession(135),
			started:          make(chan struct{}),
			canceled:         make(chan struct{}),
			releaseAdmission: make(chan struct{}),
		}
		var releaseOnce sync.Once
		releaseAdmission := func() { releaseOnce.Do(func() { close(session.releaseAdmission) }) }
		collector := &senderObservationCollector{}
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		binding := testBinding(136)
		attempt := newPeerAttempt(peerAttemptConfig{
			factory: factory, session: session, operation: testPeerOperation(testOperationID(137)),
			offer:  v2signal.Offer{Binding: binding, SDP: "v=0\r\ns=receiver\r\n"},
			onDone: func(*peerAttempt, error) {},
		})
		var work sync.WaitGroup
		work.Add(1)
		attempt.start(context.Background(), &work, turnsession.OfferGrant{})
		t.Cleanup(func() {
			releaseAdmission()
			attempt.stop(context.Canceled)
			_ = channel.Close()
			receiveTest(t, attempt.done)
			work.Wait()
			select {
			case owner := <-session.ownedAdmissions:
				_ = owner.Close()
			default:
			}
		})

		receiveTest(t, session.controls)
		peer.emitCandidate(&pion.ICECandidate{
			Foundation: "1", Priority: 1, Address: "10.0.0.8", Port: 43000,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1,
		})
		receiveTest(t, session.started)

		peer.emitDataChannel(&pion.DataChannel{})
		receiveTest(t, session.canceled)
		// Wait for acceptCandidateDelivery to process the canceled uncertain result
		// before admission snapshots the final SenderCandidateCounts.
		synctest.Wait()
		releaseAdmission()
		if admitted := receiveTest(t, session.admissions); admitted != channel {
			t.Fatal("admission did not receive the open direct channel")
		}
		receiveTest(t, attempt.done)
		if !attempt.admitted() {
			t.Fatal("sender attempt exited without recording admission")
		}
		synctest.Wait()

		observations := collector.forAttempt(binding.AttemptID)
		if !senderAttemptReachedTerminal(observations, SenderAttemptAdmitted) {
			t.Fatalf("expected SenderAttemptAdmitted, got %v", attemptObservationStages(observations))
		}
		last := observations[len(observations)-1]
		if last.CandidateCounts == nil || last.CandidateCounts.LocalEmitted != 0 {
			t.Fatalf("canceled uncertain candidate counted as LocalEmitted: %+v", last.CandidateCounts)
		}
	})
}

func TestCandidateAdmissionUpgradesReservedSTUNSlotWhenLateMappingArrives(t *testing.T) {
	t.Run("reserved_slot_claimed_after_provenance_upgrade", func(t *testing.T) {
		peer := newTestPeerConnection()
		accept := candidateAdmission(peer, 12)
		fillers := []pion.ICECandidate{
			{Foundation: "1", Priority: 100, Address: "192.168.1.2", Port: 5000, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
			{Foundation: "1", Priority: 100, Address: "192.168.1.2", Port: 5001, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
			{Foundation: "2", Priority: 100, Address: "2001:db8::1", Port: 5000, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
			{Foundation: "2", Priority: 100, Address: "2001:db8::1", Port: 5001, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
			{Foundation: "3", Priority: 100, Address: "198.51.100.1", Port: 5000, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1},
			{Foundation: "3", Priority: 100, Address: "198.51.100.1", Port: 5001, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1},
			{Foundation: "4", Priority: 100, Address: "192.168.1.2", Port: 5000, Protocol: pion.ICEProtocolTCP, Typ: pion.ICECandidateTypeHost, Component: 1, TCPType: "passive"},
			{Foundation: "4", Priority: 100, Address: "192.168.1.2", Port: 5001, Protocol: pion.ICEProtocolTCP, Typ: pion.ICECandidateTypeHost, Component: 1, TCPType: "passive"},
			{Foundation: "5", Priority: 100, Address: "192.168.1.2", Port: 5002, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
			{Foundation: "5", Priority: 100, Address: "192.168.1.2", Port: 5003, Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Component: 1},
		}
		for i := range fillers {
			if !accept(&fillers[i]) {
				t.Fatalf("filler %d unexpectedly rejected", i)
			}
		}

		sameTuple := pion.ICECandidate{
			Foundation: "6", Priority: 100, Address: "203.0.113.1", Port: 6000,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1,
			RelatedAddress: "192.168.1.2", RelatedPort: 6000,
		}
		// Ordinary STUN lacks mapped provenance and is rejected by the mapped reserve.
		if accept(&sameTuple) {
			t.Fatal("ordinary STUN candidate consumed reserved mapped slot")
		}
		// Once the late gateway lease grants mapped provenance, the same tuple is admitted.
		peer.mu.Lock()
		peer.mapped = map[string]bool{sameTuple.ToJSON().Candidate: true}
		peer.mu.Unlock()
		if !accept(&sameTuple) {
			t.Fatal("late trusted mapped candidate failed to claim reserved slot")
		}
	})

	t.Run("already_accepted_stun_deduplicates_without_extra_signal", func(t *testing.T) {
		peer := newTestPeerConnection()
		accept := candidateAdmission(peer, 12)
		sameTuple := pion.ICECandidate{
			Foundation: "6", Priority: 100, Address: "203.0.113.1", Port: 6000,
			Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Component: 1,
			RelatedAddress: "192.168.1.2", RelatedPort: 6000,
		}
		if !accept(&sameTuple) {
			t.Fatal("ordinary STUN candidate should be admitted when budget is open")
		}
		peer.mu.Lock()
		peer.mapped = map[string]bool{sameTuple.ToJSON().Candidate: true}
		peer.mu.Unlock()
		if accept(&sameTuple) {
			t.Fatal("upgraded mapped candidate duplicated an already-admitted STUN path")
		}
	})
}
