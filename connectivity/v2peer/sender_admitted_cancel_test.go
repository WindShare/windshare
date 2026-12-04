package v2peer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/v2peer/internal/candidatewriter"
	"github.com/windshare/windshare/connectivity/v2signal"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
)

type gatedAdmitPeerSession struct {
	*testPeerSession
	settlementStarted chan context.Context
	releaseAdmission  chan struct{}
}

func (session *gatedAdmitPeerSession) AdmitPeerChannel(
	ctx context.Context,
	channel protocolsession.FrameChannel,
	control sendersession.PeerAdmissionControl,
) (sendersession.PeerAdmissionResult, error) {
	observed := channel
	if owner, ok := channel.(*ownedPeerDataChannel); ok {
		observed = owner.PeerDataChannel
	}
	session.admissions <- observed
	session.ownedAdmissions <- channel
	grantOperation := testOperationID(251)
	if !control.BeginAuthenticatedSettlement(grantOperation, session.lane) {
		_ = channel.Close()
		return sendersession.PeerAdmissionResult{
			Disposition:      sendersession.PeerAdmissionSilentClose,
			ResponseDelivery: sendersession.PeerResponseNotAttempted,
			LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
		}, context.Canceled
	}
	session.settlementStarted <- ctx
	select {
	case <-session.releaseAdmission:
	case <-ctx.Done():
		_ = channel.Close()
		return sendersession.PeerAdmissionResult{
			SettlementBegan:  true,
			GrantOperationID: grantOperation,
			Lane:             session.lane,
			Disposition:      sendersession.PeerAdmissionAccepted,
			ResponseDelivery: sendersession.PeerResponseDelivered,
			LaneAttachment:   sendersession.PeerLaneAttachmentFailed,
		}, ctx.Err()
	}
	return sendersession.PeerAdmissionResult{
		SettlementBegan:  true,
		GrantOperationID: grantOperation,
		Lane:             session.lane,
		Disposition:      sendersession.PeerAdmissionAccepted,
		ResponseDelivery: sendersession.PeerResponseDelivered,
		LaneAttachment:   sendersession.PeerLaneAttached,
	}, nil
}

type waitingForHelloPeerSession struct {
	*testPeerSession
	waiting chan context.Context
}

func (session *waitingForHelloPeerSession) AdmitPeerChannel(
	ctx context.Context,
	channel protocolsession.FrameChannel,
	_ sendersession.PeerAdmissionControl,
) (sendersession.PeerAdmissionResult, error) {
	session.waiting <- ctx
	<-ctx.Done()
	_ = channel.Close()
	return sendersession.PeerAdmissionResult{
		Disposition:      sendersession.PeerAdmissionSilentClose,
		ResponseDelivery: sendersession.PeerResponseNotAttempted,
		LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
	}, ctx.Err()
}

func TestSenderAdmittedCancelDuringPendingAdmissionDoesNotAbortLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		baseSession := newTestPeerSession(141)
		session := &gatedAdmitPeerSession{
			testPeerSession:   baseSession,
			settlementStarted: make(chan context.Context, 1),
			releaseAdmission:  make(chan struct{}),
		}
		handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
		defer stopSenderTestRuntime(t, cancel, runDone)

		op, binding := sendSenderTestOffer(t, handler, ctx, 142)
		receiveTest(t, peer.remote)
		receiveTest(t, session.controls)

		peer.emitDataChannel(&pion.DataChannel{})
		receiveTest(t, session.admissions)
		admittedOwner := receiveTest(t, session.ownedAdmissions)
		admissionCtx := receiveTest(t, session.settlementStarted)

		// Simulate low-RTT LAN race: receiver receives LaneAccept and retires
		// peer_offer with CancelReasonAdmitted before sender finishes AdmitPeerChannel.
		if err := handler.RetireSignaling(ctx, op); err != nil {
			t.Fatalf("retire signaling during pending admission: %v", err)
		}
		synctest.Wait()
		if admissionCtx.Err() != nil {
			t.Fatalf("RetireSignaling canceled in-flight admission context: %v", admissionCtx.Err())
		}

		close(session.releaseAdmission)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			_, retired := handler.retiredOperations[op.ID()]
			return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0 && retired
		})
		if channel.State() != framechannel.Open {
			t.Fatalf("admitted channel closed after RetireSignaling: %v", channel.State())
		}
		select {
		case <-peer.closed:
			t.Fatal("RetireSignaling closed admitted PeerConnection")
		default:
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("RetireSignaling emitted operation failure: %+v", failure)
		default:
		}

		// Later post-admission transport failure closes the admitted lane
		// without mislabeling the disconnect as an admission failure.
		transportErr := errors.New("post-admission network reset")
		channel.Fail(transportErr)
		_ = admittedOwner.Close()
		receiveTest(t, peer.closed)
		observed := collector.forAttempt(binding.AttemptID)
		if len(observed) == 0 || observed[len(observed)-1].Stage != SenderAttemptAdmitted {
			t.Fatalf("sender attempt terminal observations = %+v, want terminal SenderAttemptAdmitted", observed)
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("post-admission transport failure sent FailPeerOperation: %+v", failure)
		default:
		}
	})
}

func TestSenderPrematureAdmittedCancelBeforeAdmissionAbortsAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := newTestPeerConnection()
		factory := mustTestFactory(t, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
		})
		session := newTestPeerSession(145)
		handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
		defer stopSenderTestRuntime(t, cancel, runDone)

		op, _ := sendSenderTestOffer(t, handler, ctx, 146)
		receiveTest(t, peer.remote)
		receiveTest(t, session.controls)

		// No DataChannel has opened yet, so RetireSignaling cannot reflect a
		// legitimate LaneAccept and must abort the attempt instead of pinning it.
		if err := handler.RetireSignaling(ctx, op); err != nil {
			t.Fatalf("premature retire signaling: %v", err)
		}
		receiveTest(t, peer.closed)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0 && len(handler.turnPaths) == 0
		})
	})
}

func TestSenderPrematureAdmittedCancelAfterOpenBeforeLaneHelloAbortsAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		session := &waitingForHelloPeerSession{
			testPeerSession: newTestPeerSession(147),
			waiting:         make(chan context.Context, 1),
		}
		handler, ctx, cancel, runDone := startSenderTestRuntime(t, factory, session)
		defer stopSenderTestRuntime(t, cancel, runDone)

		op, binding := sendSenderTestOffer(t, handler, ctx, 148)
		receiveTest(t, peer.remote)
		receiveTest(t, session.controls)

		peer.emitDataChannel(&pion.DataChannel{})
		admissionCtx := receiveTest(t, session.waiting)

		// DataChannel is open (peerPhaseAdmissionWaiting), but LaneHello has
		// not been authenticated yet, so RetireSignaling must abort
		// immediately instead of pinning the attempt until admission timeout.
		if err := handler.RetireSignaling(ctx, op); err != nil {
			t.Fatalf("premature retire signaling while waiting for LaneHello: %v", err)
		}
		receiveTest(t, admissionCtx.Done())
		receiveTest(t, peer.closed)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil && len(handler.inFlight) == 0 && len(handler.turnPaths) == 0
		})
		observed := collector.forAttempt(binding.AttemptID)
		if len(observed) == 0 {
			t.Fatal("missing sender attempt observations")
		}
		last := observed[len(observed)-1]
		if last.Stage != SenderAttemptFailed || last.Failure == nil ||
			last.Failure.TypedPeerErrorCode != TypedPeerErrorCancelled ||
			last.Failure.Termination.Cause != "offer_canceled" {
			t.Fatalf("terminal observation = %+v, want offer_canceled failure", last)
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("canceled waiting admission emitted operation failure: %+v", failure)
		default:
		}
	})
}

func TestSenderAdmittedCancelAfterSettlementFailurePreservesAdmissionFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{})
		session := newTestPeerSession(149)
		binding := testBinding(150)
		attempt := newPeerAttempt(peerAttemptConfig{
			factory:   factory,
			session:   session,
			operation: testPeerOperation(testOperationID(151)),
			offer:     v2signal.Offer{Binding: binding, SDP: "v=0\r\ns=receiver\r\n"},
			onDone:    func(*peerAttempt, error) {},
		})

		ctx := context.Background()
		attempt.recorder.begin()
		if _, err := attempt.phases.beginNegotiation(ctx); err != nil {
			t.Fatalf("begin negotiation: %v", err)
		}
		attempt.recorder.negotiationDeadlineArmed()
		attempt.recorder.complete(SenderAttemptAnswerCreated, SenderCandidateCounts{}, SenderAttemptObservation{})
		attempt.recorder.complete(SenderAttemptAnswerSent, SenderCandidateCounts{}, SenderAttemptObservation{})
		if _, ok, err := attempt.phases.beginAdmission(ctx); err != nil || !ok {
			t.Fatalf("begin admission: ok=%t err=%v", ok, err)
		}
		attempt.recorder.dataChannelOpened(SenderCandidateCounts{})
		if !attempt.phases.beginAuthenticatedSettlement() {
			t.Fatal("begin authenticated settlement failed")
		}
		grantOp := testOperationID(252)
		attempt.recorder.laneHelloAuthenticated(grantOp, session.lane)
		attempt.recorder.admissionSettled(sendersession.PeerAdmissionResult{
			SettlementBegan:  true,
			GrantOperationID: grantOp,
			Lane:             session.lane,
			Disposition:      sendersession.PeerAdmissionAccepted,
			ResponseDelivery: sendersession.PeerResponseDelivered,
			LaneAttachment:   sendersession.PeerLaneAttachmentFailed,
		}, SenderCandidateCounts{})
		if !attempt.phases.settleSenderAdmission(true, false) {
			t.Fatal("settle post-settlement failure failed")
		}

		// A legitimate RetireSignaling racing with finish after local lane
		// installation fails must not downgrade into Cancel and
		// misclassify the admission failure as offer_canceled.
		cancelDone := make(chan error, 1)
		go func() {
			cancelDone <- attempt.retireSignaling(ctx)
		}()
		synctest.Wait()

		_ = attempt.finish(
			ctx,
			errors.Join(errChannelAdmission, errors.New("local lane install failed")),
			nil,
			false,
		)
		attempt.closeInbox()
		close(attempt.done)
		if err := receiveTest(t, cancelDone); err != nil {
			t.Fatalf("admitted cancel after settlement failure: %v", err)
		}

		observed := collector.forAttempt(binding.AttemptID)
		if len(observed) == 0 {
			t.Fatal("missing sender attempt observations")
		}
		last := observed[len(observed)-1]
		if last.Stage != SenderAttemptFailed || last.Failure == nil ||
			last.Failure.TypedPeerErrorCode != TypedPeerErrorAdmission ||
			last.Failure.Termination.Cause != "admission_failure" {
			t.Fatalf("terminal observation = %+v, want admission_failure", last)
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("post-settlement failure emitted FailPeerOperation: %+v", failure)
		default:
		}
	})
}

type blockedCandidateResult struct {
	disposition protocolsession.OperationDisposition
	err         error
}

type blockedCandidatePeerSession struct {
	sendersession.PeerSession
	candidateEntered chan context.Context
	candidateRelease chan blockedCandidateResult
}

func (session *blockedCandidatePeerSession) SendPeerControl(
	ctx context.Context,
	op protocolsession.Operation,
	kind protocolsession.MessageKind,
	body []byte,
) (protocolsession.OperationDisposition, error) {
	if kind == protocolsession.MessagePeerCandidate {
		session.candidateEntered <- ctx
		result := <-session.candidateRelease
		return result.disposition, result.err
	}
	return session.PeerSession.SendPeerControl(ctx, op, kind, body)
}

func TestSenderCandidateDropBeforeDataChannelOpenEventDoesNotCancelAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := &senderObservationCollector{}
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		factory := mustTestFactoryWithSenderCollector(t, collector, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		baseSession := newTestPeerSession(153)
		gated := &gatedAdmitPeerSession{
			testPeerSession:   baseSession,
			settlementStarted: make(chan context.Context, 1),
			releaseAdmission:  make(chan struct{}),
		}
		session := &blockedCandidatePeerSession{
			PeerSession:      gated,
			candidateEntered: make(chan context.Context, 1),
			candidateRelease: make(chan blockedCandidateResult, 1),
		}
		binding := testBinding(154)
		attempt := newPeerAttempt(peerAttemptConfig{
			factory:   factory,
			session:   session,
			operation: testPeerOperation(testOperationID(155)),
			offer:     v2signalOffer(binding),
			onDone:    func(*peerAttempt, error) {},
		})
		attempt.recorder.begin()
		attempt.recorder.negotiationDeadlineArmed()
		attempt.recorder.complete(SenderAttemptAnswerCreated, SenderCandidateCounts{}, SenderAttemptObservation{})
		attempt.recorder.complete(SenderAttemptAnswerSent, SenderCandidateCounts{}, SenderAttemptObservation{})

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		attempt.cancel = cancel
		phaseContext, err := attempt.phases.beginNegotiation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.phases.terminate(nil)
		execution := newAttemptExecution(attempt, ctx, peer)
		execution.phaseContext = phaseContext
		defer execution.close(nil)

		if err := execution.sendLocalCandidate(v2signal.Candidate{
			Binding: binding, Candidate: "candidate:1 1 UDP 2122252543 10.0.0.1 50000 typ host",
		}); err != nil {
			t.Fatalf("enqueue in-flight candidate: %v", err)
		}
		candidateCtx := receiveTest(t, session.candidateEntered)

		if err := execution.startDataChannel(channel); err != nil {
			t.Fatalf("start DataChannel: %v", err)
		}
		receiveTest(t, baseSession.admissions)
		receiveTest(t, baseSession.ownedAdmissions)
		admissionCtx := receiveTest(t, gated.settlementStarted)

		// DataChannel Open must cancel the candidate signaling context immediately
		// without waiting for runEvents to drain attemptDataChannelOpen.
		receiveTest(t, candidateCtx.Done())

		// Reproduce the low-RTT LAN race: sessioncore suppressed peer_offer upon
		// CANCEL(CancelReasonAdmitted) before the in-flight candidate returned,
		// and candidateWriter.Results() is selected before attemptDataChannelOpen.
		session.candidateRelease <- blockedCandidateResult{disposition: protocolsession.OperationDrop}
		delivery := receiveTest(t, execution.candidateWriter.Results())
		if !errors.Is(delivery.Err, errCandidateDropped) {
			t.Fatalf("candidate delivery = %+v, want errCandidateDropped", delivery)
		}
		if execution.localCandidatesStopped || !execution.signaling {
			t.Fatalf("precondition violated: localCandidatesStopped=%t signaling=%t",
				execution.localCandidatesStopped, execution.signaling)
		}

		terminal, terminalErr := execution.settleEventTerminal(false, execution.acceptCandidateDelivery(delivery))
		if terminal || terminalErr != nil {
			t.Fatalf("raced candidate drop terminated attempt: terminal=%t err=%v", terminal, terminalErr)
		}
		if admissionCtx.Err() != nil {
			t.Fatalf("raced candidate drop canceled admission context: %v", admissionCtx.Err())
		}

		// Complete the rest of the lifecycle with RetireSignaling also queued.
		retireDone := make(chan error, 1)
		go func() {
			retireDone <- attempt.retireSignaling(ctx)
		}()
		runDone := make(chan error, 1)
		go func() {
			runDone <- execution.runEvents()
		}()
		if err := receiveTest(t, retireDone); err != nil {
			t.Fatalf("retire signaling: %v", err)
		}
		synctest.Wait()
		if admissionCtx.Err() != nil {
			t.Fatalf("RetireSignaling canceled admission context: %v", admissionCtx.Err())
		}

		close(gated.releaseAdmission)
		if err := receiveTest(t, runDone); err != nil {
			t.Fatalf("runEvents = %v, want nil", err)
		}
		if !attempt.admitted() {
			t.Fatal("attempt did not settle as admitted")
		}
		if channel.State() != framechannel.Open {
			t.Fatalf("admitted channel closed: %v", channel.State())
		}
		observed := collector.forAttempt(binding.AttemptID)
		if len(observed) == 0 || observed[len(observed)-1].Stage != SenderAttemptAdmitted {
			t.Fatalf("sender attempt observations = %+v, want terminal SenderAttemptAdmitted", observed)
		}
	})
}

func TestSenderQueuedLocalCandidateAfterOpenDoesNotFailAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		factory := mustTestFactory(t, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		baseSession := newTestPeerSession(156)
		gated := &gatedAdmitPeerSession{
			testPeerSession:   baseSession,
			settlementStarted: make(chan context.Context, 1),
			releaseAdmission:  make(chan struct{}),
		}
		binding := testBinding(157)
		attempt := newPeerAttempt(peerAttemptConfig{
			factory:   factory,
			session:   gated,
			operation: testPeerOperation(testOperationID(158)),
			offer:     v2signalOffer(binding),
			onDone:    func(*peerAttempt, error) {},
		})
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		attempt.cancel = cancel
		phaseContext, err := attempt.phases.beginNegotiation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.phases.terminate(nil)
		execution := newAttemptExecution(attempt, ctx, peer)
		execution.phaseContext = phaseContext
		defer func() {
			close(gated.releaseAdmission)
			_ = execution.close(nil)
		}()

		if err := execution.startDataChannel(channel); err != nil {
			t.Fatalf("start DataChannel: %v", err)
		}
		receiveTest(t, baseSession.admissions)
		receiveTest(t, baseSession.ownedAdmissions)
		admissionCtx := receiveTest(t, gated.settlementStarted)

		// A local candidate event queued ahead of attemptDataChannelOpen must be
		// ignored instead of surfacing context.Canceled from the stopped writer.
		if execution.localCandidatesStopped {
			t.Fatal("precondition violated: localCandidatesStopped already set before runEvents")
		}
		if err := execution.candidateWriter.Enqueue([]byte("late")); !errors.Is(err, context.Canceled) {
			t.Fatalf("candidateWriter.Enqueue after DataChannel Open = %v, want context.Canceled", err)
		}
		if err := execution.sendLocalCandidate(v2signal.Candidate{
			Binding: binding, Candidate: "candidate:2 1 UDP 2122252543 10.0.0.2 50001 typ host",
		}); err != nil {
			t.Fatalf("queued local candidate after DataChannel Open failed: %v", err)
		}
		if !execution.localCandidatesStopped {
			t.Fatal("sendLocalCandidate did not reconcile localCandidatesStopped")
		}
		if admissionCtx.Err() != nil {
			t.Fatalf("queued local candidate canceled admission context: %v", admissionCtx.Err())
		}
	})
}

func TestSenderCandidateErrorDuringHelloWaitPreservesOpenChannelAndRealCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := newTestPeerConnection()
		channel := newTestPeerChannel()
		factory := mustTestFactory(t, Config{
			PeerConnections: PeerConnectionFactoryFunc(func(pion.Configuration) (PeerConnection, error) {
				return peer, nil
			}),
			DataChannels: DataChannelAdapterFunc(func(*pion.DataChannel) (PeerDataChannel, error) {
				return channel, nil
			}),
		})
		waiting := &waitingForHelloPeerSession{
			testPeerSession: newTestPeerSession(159),
			waiting:         make(chan context.Context, 1),
		}
		binding := testBinding(160)
		attempt := newPeerAttempt(peerAttemptConfig{
			factory:   factory,
			session:   waiting,
			operation: testPeerOperation(testOperationID(161)),
			offer:     v2signalOffer(binding),
			onDone:    func(*peerAttempt, error) {},
		})
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		attempt.cancel = cancel
		phaseContext, err := attempt.phases.beginNegotiation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.phases.terminate(nil)
		execution := newAttemptExecution(attempt, ctx, peer)
		execution.phaseContext = phaseContext
		defer execution.close(nil)

		if err := execution.startDataChannel(channel); err != nil {
			t.Fatalf("start DataChannel: %v", err)
		}
		admissionCtx := receiveTest(t, waiting.waiting)

		// Even before LaneHello authenticates, a late relay candidate send error
		// arriving before attemptDataChannelOpen must not kill the open DataChannel.
		terminal, terminalErr := execution.settleEventTerminal(false, execution.acceptCandidateDelivery(candidatewriter.Result{
			Delivered: false,
			Err:       errors.New("transient relay candidate send failure"),
		}))
		if terminal || terminalErr != nil {
			t.Fatalf("post-open candidate error terminated waiting admission: terminal=%t err=%v", terminal, terminalErr)
		}
		if admissionCtx.Err() != nil {
			t.Fatalf("post-open candidate error canceled waiting admission: %v", admissionCtx.Err())
		}

		// A genuine Cancel arriving while waiting for LaneHello must still abort
		// admission immediately.
		runDone := make(chan error, 1)
		go func() {
			runDone <- execution.runEvents()
		}()
		if err := attempt.cancelOperation(ctx); err != nil {
			t.Fatalf("cancel waiting admission: %v", err)
		}
		receiveTest(t, admissionCtx.Done())
		_ = receiveTest(t, runDone)
	})
}
