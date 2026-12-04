package v2peer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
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
		if err := handler.Cancel(ctx, op, sendersession.PeerCancelAdmitted); err != nil {
			t.Fatalf("admitted cancel during pending admission: %v", err)
		}
		synctest.Wait()
		if admissionCtx.Err() != nil {
			t.Fatalf("PeerCancelAdmitted canceled in-flight admission context: %v", admissionCtx.Err())
		}

		close(session.releaseAdmission)
		var attempt *peerAttempt
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			attempt = handler.attempts[op.ID()]
			handler.mu.Unlock()
			return attempt != nil && attempt.attached()
		})
		if channel.State() != framechannel.Open {
			t.Fatalf("admitted channel closed after PeerCancelAdmitted: %v", channel.State())
		}
		select {
		case <-peer.closed:
			t.Fatal("PeerCancelAdmitted closed admitted PeerConnection")
		default:
		}
		select {
		case failure := <-session.failures:
			t.Fatalf("PeerCancelAdmitted emitted operation failure: %+v", failure)
		default:
		}

		// Later post-admission transport failure exits cleanly without
		// mislabeling the disconnect as an admission failure.
		transportErr := errors.New("post-admission network reset")
		channel.Fail(transportErr)
		_ = admittedOwner.Close()
		receiveTest(t, attempt.done)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil
		})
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

		// No DataChannel has opened yet, so PeerCancelAdmitted cannot reflect a
		// legitimate LaneAccept and must abort the attempt instead of pinning it.
		if err := handler.Cancel(ctx, op, sendersession.PeerCancelAdmitted); err != nil {
			t.Fatalf("premature admitted cancel: %v", err)
		}
		receiveTest(t, peer.closed)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil && len(handler.paths) == 0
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
		// not been authenticated yet, so PeerCancelAdmitted must abort
		// immediately instead of pinning the attempt until admission timeout.
		if err := handler.Cancel(ctx, op, sendersession.PeerCancelAdmitted); err != nil {
			t.Fatalf("premature admitted cancel while waiting for LaneHello: %v", err)
		}
		receiveTest(t, admissionCtx.Done())
		receiveTest(t, peer.closed)
		assertPeerState(t, func() bool {
			handler.mu.Lock()
			defer handler.mu.Unlock()
			return handler.attempts[op.ID()] == nil && len(handler.paths) == 0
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

		// A legitimate PeerCancelAdmitted racing with finish after local lane
		// installation fails must not downgrade into PeerCancelAborted and
		// misclassify the admission failure as offer_canceled.
		cancelDone := make(chan error, 1)
		go func() {
			cancelDone <- attempt.cancelOperation(ctx, sendersession.PeerCancelAdmitted)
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
