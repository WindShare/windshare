package v2peer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/turnsession"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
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
	assertPeerState(t, attempt.attached)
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
	if err := attempt.cancelOperation(ctx); err != nil {
		t.Fatalf("signaling retirement waited on the blocked candidate: %v", err)
	}
	if channel.State() != framechannel.Open {
		t.Fatal("retiring blocked signaling closed the admitted channel")
	}
}
