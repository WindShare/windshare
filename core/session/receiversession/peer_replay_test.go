package receiversession

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session"

	"github.com/windshare/windshare/core/session/protocolsession"
	"github.com/windshare/windshare/core/session/sendersession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestAmbiguousPeerOfferReplayPrecedesCandidateAcrossLaneMigration(t *testing.T) {
	for _, deliveredBeforeError := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivered-before-error-%t", deliveredBeforeError), func(t *testing.T) {
			fixture := newVerticalFixture(t)
			handlers := make(chan *peerReplayHandler, 4)
			fixture.senderConfig.Peers = peerReplayHandlerFactory(handlers, nil)
			fixture.rebuildSender(t)

			initialSender, initialReceiverBase := newObservedChannelPair()
			initialReceiver := &ambiguousObservedChannel{observedMemoryChannel: initialReceiverBase}
			sender, receiver := connectPeerReplayPair(
				t, fixture.senderFactory, fixture.receiverFactory, initialSender, initialReceiver,
			)
			defer sender.Close()
			defer receiver.Close()
			handler := <-handlers

			secondary, _, secondaryReceiver, _ := attachObservedLane(
				t, fixture.senderFactory, receiver, 0,
			)
			initialDone, ok := receiver.core.LaneDone(runtimeIdentity(receiver))
			if !ok {
				t.Fatal("initial receiver lane missing")
			}
			secondarySendsBefore := secondaryReceiver.sends.Load()
			initialReceiver.failNextSend(
				deliveredBeforeError, errors.New("peer offer transport acceptance is ambiguous"),
			)

			offer := peerReplayBody(t, "offer-with-ambiguous-transport-result")
			call, err := trackedRequests(receiver.rpc).BeginOn(
				context.Background(), new(runtimeIdentity(receiver)), protocolsession.MessagePeerOffer, offer,
			)
			if err != nil {
				t.Fatalf("ambiguous peer offer was rejected locally: %v", err)
			}
			operation := &PeerOperation{
				rpc: receiver.rpc, call: call, token: new(receiverPeerOperationToken),
			}
			operationID := operation.OperationID()
			if operationID.IsZero() {
				t.Fatal("ambiguous peer offer retained no operation authority")
			}
			if deliveredBeforeError {
				assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerOffer, operationID)
			}
			select {
			case <-initialDone:
			case <-time.After(time.Second):
				t.Fatal("ambiguous initial lane did not drain")
			}

			candidate := peerReplayBody(t, "candidate-after-offer")
			if _, err := operation.SendCandidate(context.Background(), candidate); err != nil {
				t.Fatalf("candidate migration: %v", err)
			}
			if !deliveredBeforeError {
				assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerOffer, operationID)
			}
			assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerCandidate, operationID)
			if got := secondaryReceiver.sends.Load() - secondarySendsBefore; got != 2 {
				t.Fatalf("replacement lane sent %d frames; want exact offer replay then candidate", got)
			}
			select {
			case event := <-handler.events:
				t.Fatalf("exact offer replay redispatched handler event kind=%d operation=%x", event.kind, event.operationID)
			default:
			}

			if _, ok := receiver.core.LaneDone(secondary); !ok {
				t.Fatal("replacement receiver lane missing")
			}
			if receiver.Err() != nil || sender.Err() != nil {
				t.Fatalf("request replay escaped its operation receiver=%v sender=%v", receiver.Err(), sender.Err())
			}

			assertReceiverPeerTermination(
				t,
				operation,
				operation.Terminate(context.Background()),
				PeerTerminalAuthorityLocal,
				PeerProvenanceLocalExplicitStop,
				PeerTerminalOperationOnly,
				PeerProvenanceLocalExplicitStop,
			)
			assertPeerReplayCancel(t, handler.cancels, operationID)
			assertRequestsRetired(t, receiver.rpc)
			assertSiblingSessionHealthy(t, fixture, handlers)
		})
	}
}

func TestAmbiguousPeerOfferReplaySurvivesRepeatedLaneFailure(t *testing.T) {
	fixture := newVerticalFixture(t)
	handlers := make(chan *peerReplayHandler, 4)
	fixture.senderConfig.Peers = peerReplayHandlerFactory(handlers, nil)
	fixture.rebuildSender(t)

	initialSender, initialReceiverBase := newObservedChannelPair()
	initialReceiver := &ambiguousObservedChannel{observedMemoryChannel: initialReceiverBase}
	sender, receiver := connectPeerReplayPair(
		t, fixture.senderFactory, fixture.receiverFactory, initialSender, initialReceiver,
	)
	defer sender.Close()
	defer receiver.Close()
	handler := <-handlers

	failingIdentity, failingReceiver := attachAmbiguousPeerReplayLane(
		t, fixture.senderFactory, receiver,
	)
	healthyIdentity, healthyReceiver := attachAmbiguousPeerReplayLane(t, fixture.senderFactory, receiver)
	initialDone, ok := receiver.core.LaneDone(runtimeIdentity(receiver))
	if !ok {
		t.Fatal("initial receiver lane missing")
	}
	initialReceiver.failNextSend(false, errors.New("initial peer offer was not delivered"))
	offer := peerReplayBody(t, "offer-across-two-ambiguous-lanes")
	call, err := trackedRequests(receiver.rpc).BeginOn(
		context.Background(), new(runtimeIdentity(receiver)), protocolsession.MessagePeerOffer, offer,
	)
	if err != nil {
		t.Fatalf("ambiguous peer offer was rejected locally: %v", err)
	}
	operation := &PeerOperation{
		rpc: receiver.rpc, call: call, token: new(receiverPeerOperationToken),
	}
	operationID := operation.OperationID()
	if operationID.IsZero() {
		t.Fatal("ambiguous peer offer retained no operation authority")
	}
	select {
	case <-initialDone:
	case <-time.After(time.Second):
		t.Fatal("ambiguous initial lane did not drain")
	}

	failReplacement := new(atomic.Bool)
	failReplacement.Store(true)
	failingReceiver.failFirstSend(failReplacement)
	healthyReceiver.failFirstSend(failReplacement)
	failingSendsBefore := failingReceiver.sends.Load()
	healthySendsBefore := healthyReceiver.sends.Load()

	candidate := peerReplayBody(t, "candidate-after-repeated-offer-failure")
	disposition, err := operation.SendCandidate(context.Background(), candidate)
	if err != nil || disposition != protocolsession.OperationDeliver {
		t.Fatalf("candidate after repeated offer failure = disposition %d, error %v", disposition, err)
	}
	assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerOffer, operationID)
	assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerCandidate, operationID)
	select {
	case event := <-handler.events:
		t.Fatalf("exact offer replay redispatched handler event kind=%d operation=%x", event.kind, event.operationID)
	default:
	}

	firstSends := failingReceiver.sends.Load() - failingSendsBefore
	secondSends := healthyReceiver.sends.Load() - healthySendsBefore
	if firstSends+secondSends != 3 || firstSends < 1 || secondSends < 1 {
		t.Fatalf("replacement attempts=%d/%d, want one failed replay followed by replay and candidate", firstSends, secondSends)
	}
	survivor := healthyIdentity
	if firstSends == 2 {
		survivor = failingIdentity
	}
	if _, ok := receiver.core.LaneDone(survivor); !ok {
		t.Fatal("successful replacement lane missing")
	}
	if receiver.Err() != nil || sender.Err() != nil {
		t.Fatalf("dependency replay escaped its operation receiver=%v sender=%v", receiver.Err(), sender.Err())
	}

	assertReceiverPeerTermination(
		t,
		operation,
		operation.Terminate(context.Background()),
		PeerTerminalAuthorityLocal,
		PeerProvenanceLocalExplicitStop,
		PeerTerminalOperationOnly,
		PeerProvenanceLocalExplicitStop,
	)
	assertRequestsRetired(t, receiver.rpc)
	assertPeerReplayCancel(t, handler.cancels, operationID)
	assertRequestsRetired(t, receiver.rpc)
	assertSiblingSessionHealthy(t, fixture, handlers)
}

func TestAmbiguousPeerOfferCancelOnReplacementLaneDoesNotReplayOffer(t *testing.T) {
	fixture := newVerticalFixture(t)
	handlers := make(chan *peerReplayHandler, 4)
	fixture.senderConfig.Peers = peerReplayHandlerFactory(handlers, nil)
	fixture.rebuildSender(t)

	initialSender, initialReceiverBase := newObservedChannelPair()
	initialReceiver := &ambiguousObservedChannel{observedMemoryChannel: initialReceiverBase}
	sender, receiver := connectPeerReplayPair(
		t, fixture.senderFactory, fixture.receiverFactory, initialSender, initialReceiver,
	)
	defer sender.Close()
	defer receiver.Close()
	handler := <-handlers

	secondary, _, secondaryReceiver, _ := attachObservedLane(
		t, fixture.senderFactory, receiver, 0,
	)
	initialDone, ok := receiver.core.LaneDone(runtimeIdentity(receiver))
	if !ok {
		t.Fatal("initial receiver lane missing")
	}
	secondarySendsBefore := secondaryReceiver.sends.Load()
	initialReceiver.failNextSend(
		false, errors.New("peer offer transport acceptance is ambiguous"),
	)

	offer := peerReplayBody(t, "offer-cancelled-before-migration")
	call, err := trackedRequests(receiver.rpc).BeginOn(
		context.Background(), new(runtimeIdentity(receiver)), protocolsession.MessagePeerOffer, offer,
	)
	if err != nil {
		t.Fatalf("ambiguous peer offer was rejected locally: %v", err)
	}
	operation := &PeerOperation{
		rpc: receiver.rpc, call: call, token: new(receiverPeerOperationToken),
	}
	select {
	case <-initialDone:
	case <-time.After(time.Second):
		t.Fatal("ambiguous initial lane did not drain")
	}

	assertReceiverPeerTermination(
		t,
		operation,
		operation.Terminate(context.Background()),
		PeerTerminalAuthorityLocal,
		PeerProvenanceLocalExplicitStop,
		PeerTerminalOperationOnly,
		PeerProvenanceLocalExplicitStop,
	)
	waitSessionCondition(t, "replacement lane transmitted cancel frame", func() bool {
		return secondaryReceiver.sends.Load() > secondarySendsBefore
	})
	// Round-trip a fresh control operation on the same replacement lane so any
	// mistakenly replayed PeerOffer queued ahead of CANCEL would already have
	// been dispatched to handler.events before this returns.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := receiver.RequestLane(ctx, 0); err != nil {
		t.Fatalf("follow-up lane request after preemptive cancel: %v", err)
	}
	// Expect exactly 2 frames on the replacement lane: 1 CANCEL + 1 RequestLane.
	if got := secondaryReceiver.sends.Load() - secondarySendsBefore; got != 2 {
		t.Fatalf("replacement lane sent %d frames; want only CANCEL and follow-up RequestLane (no replayed offer)", got)
	}
	select {
	case event := <-handler.events:
		t.Fatalf("cancelled offer was replayed and dispatched to sender handler: kind=%d op=%x", event.kind, event.operationID)
	default:
	}
	if _, ok := receiver.core.LaneDone(secondary); !ok {
		t.Fatal("replacement receiver lane missing")
	}
	if receiver.Err() != nil || sender.Err() != nil {
		t.Fatalf("preemptive cancel terminated healthy session receiver=%v sender=%v", receiver.Err(), sender.Err())
	}
	assertRequestsRetired(t, receiver.rpc)
}

func TestAmbiguousPeerAnswerExactReplaySurvivesLaneMigration(t *testing.T) {
	synctest.Test(t, testAmbiguousPeerAnswerExactReplaySurvivesLaneMigration)
}
func testAmbiguousPeerAnswerExactReplaySurvivesLaneMigration(t *testing.T) {
	fixture := newVerticalFixture(t)
	answer, err := protocolsession.EncodeBody(map[uint64]any{0: uint64(1), 1: "answer"})
	if err != nil {
		t.Fatal(err)
	}
	handlers := make(chan *peerReplayHandler, 4)
	fixture.senderConfig.Peers = peerReplayHandlerFactory(handlers, answer)
	fixture.rebuildSender(t)
	receiverConfig := fixture.receiverConfig
	receiverConfig.PeerControls = receiverPeerSemanticsForTest(protocolsession.SenderControlSemanticValidatorFunc(func(
		kind protocolsession.MessageKind,
		_ protocolsession.OperationID,
		semantic []byte,
	) error {
		if kind == protocolsession.MessagePeerAnswer && bytes.Equal(semantic, answer) {
			return nil
		}
		return protocolsession.ErrControlSemantic
	}))
	receiverFactory, err := NewFactory(receiverConfig)
	if err == nil {
		trackReceiverFactory(receiverFactory)
	}
	if err != nil {
		t.Fatal(err)
	}

	sender, receiver, initialSender, initialReceiver := connectObservedVerticalPair(
		t, fixture.senderFactory, receiverFactory,
	)
	defer sender.Close()
	defer receiver.Close()
	handler := <-handlers
	_, secondarySender, _, _ := attachObservedLane(t, fixture.senderFactory, receiver, 0)

	requestSendsBefore := initialReceiver.sends.Load()
	initialAnswerSendsBefore := initialSender.sends.Load()
	secondaryAnswerSendsBefore := secondarySender.sends.Load()
	gate := initialSender.gateNextSendResult(errors.New("peer answer accepted before disconnect"))

	call, err := trackedRequests(receiver.rpc).BeginOn(
		context.Background(), new(runtimeIdentity(receiver)), protocolsession.MessagePeerOffer, peerReplayBody(t, "offer"),
	)
	if err != nil {
		t.Fatal(err)
	}
	operation := &PeerOperation{
		rpc: receiver.rpc, call: call, token: new(receiverPeerOperationToken),
	}
	operationID := operation.OperationID()
	assertPeerReplayEvent(t, handler.events, protocolsession.MessagePeerOffer, operationID)
	select {
	case <-gate.started:
	case <-time.After(time.Second):
		t.Fatal("sender did not attempt the gated peer answer")
	}
	close(gate.release)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	receiveResult := operation.Receive(ctx)
	control := requireReceiverPeerControl(t, receiveResult)
	if control.Kind() != protocolsession.MessagePeerAnswer || !bytes.Equal(control.Body(), answer) {
		t.Fatalf("peer answer kind=%d body=%x", control.Kind(), control.Body())
	}
	waitSessionCondition(t, "ambiguous sender lane closed", func() bool { return initialSender.State() == framechannel.Closed })
	waitSessionCondition(t, "exact peer answer replay on replacement lane", func() bool {
		return secondarySender.sends.Load() == secondaryAnswerSendsBefore+1
	})
	if initialReceiver.sends.Load() != requestSendsBefore+1 ||
		initialSender.sends.Load() != initialAnswerSendsBefore+1 {
		t.Fatalf(
			"initial-lane attempts request=%d answer=%d",
			initialReceiver.sends.Load()-requestSendsBefore,
			initialSender.sends.Load()-initialAnswerSendsBefore,
		)
	}
	emptyContext, stopEmpty := context.WithCancel(context.Background())
	emptyResult := make(chan error, 1)
	go func() { _, err := receiver.rpc.AwaitPeer(emptyContext, call); emptyResult <- err }()
	synctest.Wait()
	select {
	case err := <-emptyResult:
		t.Fatalf("exact answer replay reached the consumer again: %v", err)
	default:
	}
	stopEmpty()
	<-emptyResult

	if receiver.Err() != nil || sender.Err() != nil {
		t.Fatalf("exact answer replay terminated the session receiver=%v sender=%v", receiver.Err(), sender.Err())
	}

	// The in-memory test channel closes one endpoint's receive queue only. Detach
	// its peer explicitly to model the transport-wide disconnect seen in production.
	receiver.DetachLane(runtimeIdentity(receiver))
	assertReceiverPeerTermination(
		t,
		operation,
		operation.Terminate(context.Background()),
		PeerTerminalAuthorityLocal,
		PeerProvenanceLocalExplicitStop,
		PeerTerminalOperationOnly,
		PeerProvenanceLocalExplicitStop,
	)
	assertPeerReplayCancel(t, handler.cancels, operationID)
	assertRequestsRetired(t, receiver.rpc)
	assertSiblingSessionHealthy(t, fixture, handlers)
}

type ambiguousObservedChannel struct {
	*observedMemoryChannel

	mu           sync.Mutex
	pending      *ambiguousSend
	firstFailure *atomic.Bool
}

type ambiguousSend struct {
	deliver bool
	err     error
}

func (channel *ambiguousObservedChannel) failNextSend(deliver bool, err error) {
	channel.mu.Lock()
	channel.pending = &ambiguousSend{deliver: deliver, err: err}
	channel.mu.Unlock()
}

func (channel *ambiguousObservedChannel) Send(ctx context.Context, frame framechannel.Frame) error {
	channel.mu.Lock()
	pending := channel.pending
	firstFailure := channel.firstFailure
	channel.pending = nil
	channel.mu.Unlock()
	if pending == nil && firstFailure != nil && firstFailure.CompareAndSwap(true, false) {
		pending = &ambiguousSend{err: errors.New("replacement replay transport outcome unknown")}
	}
	if pending == nil {
		return channel.observedMemoryChannel.Send(ctx, frame)
	}
	channel.sends.Add(1)
	if pending.deliver {
		if err := channel.memoryChannel.Send(ctx, frame); err != nil {
			return err
		}
	}
	return pending.err
}

type peerReplayEvent struct {
	kind        protocolsession.MessageKind
	operationID protocolsession.OperationID
}

type peerReplayHandler struct {
	session sendersession.PeerSession
	answer  []byte
	events  chan peerReplayEvent
	cancels chan protocolsession.OperationID
}

func peerReplayHandlerFactory(
	created chan<- *peerReplayHandler,
	answer []byte,
) sendersession.PeerHandlerFactory {
	return sendersession.PeerHandlerFactoryFunc(func(session sendersession.PeerSession) (sendersession.PeerHandler, error) {
		handler := &peerReplayHandler{
			session: session,
			answer:  bytes.Clone(answer),
			events:  make(chan peerReplayEvent, 8),
			cancels: make(chan protocolsession.OperationID, 4),
		}
		created <- handler
		return handler, nil
	})
}

func (handler *peerReplayHandler) HandleMessage(
	ctx context.Context,
	op protocolsession.Operation,
	message protocolsession.Message,
) error {
	operationID, ok := message.OperationID()
	if !ok {
		return session.ErrOperationMissing
	}
	handler.events <- peerReplayEvent{kind: message.Kind(), operationID: operationID}
	if message.Kind() == protocolsession.MessagePeerOffer && handler.answer != nil {
		_, err := handler.session.SendPeerControl(
			ctx, op, protocolsession.MessagePeerAnswer, handler.answer,
		)
		return err
	}
	return nil
}

func (handler *peerReplayHandler) Cancel(
	_ context.Context,
	op protocolsession.Operation,
) error {
	handler.cancels <- op.ID()
	return nil
}

func (*peerReplayHandler) RetireSignaling(
	context.Context,
	protocolsession.Operation,
) error {
	return nil
}

func (*peerReplayHandler) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (*peerReplayHandler) Close() {}

func connectPeerReplayPair(
	t *testing.T,
	senderFactory *sendersession.Factory,
	receiverFactory *Factory,
	senderChannel protocolsession.FrameChannel,
	receiverChannel protocolsession.FrameChannel,
) (*sendersession.Runtime, *Runtime) {
	t.Helper()
	accepted := make(chan struct {
		runtime *sendersession.Runtime
		err     error
	}, 1)
	go func() {
		runtime, err := senderFactory.Accept(context.Background(), senderChannel)
		accepted <- struct {
			runtime *sendersession.Runtime
			err     error
		}{runtime: runtime, err: err}
	}()
	receiver, err := receiverFactory.Connect(context.Background(), receiverChannel, transferlanes.RouteRelay)
	if err != nil {
		t.Fatal(err)
	}
	result := <-accepted
	if result.err != nil {
		receiver.Close()
		t.Fatal(result.err)
	}
	return result.runtime, receiver
}

func attachAmbiguousPeerReplayLane(
	t *testing.T,
	factory *sendersession.Factory,
	receiver *Runtime,
) (session.LaneIdentity, *ambiguousObservedChannel) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	grant, err := receiver.RequestLane(ctx, 0)
	if err != nil {
		t.Fatalf("request ambiguous replay lane: %v", err)
	}
	senderChannel, receiverBase := newObservedChannelPair()
	receiverChannel := &ambiguousObservedChannel{observedMemoryChannel: receiverBase}
	senderResult := make(chan struct {
		identity session.LaneIdentity
		err      error
	}, 1)
	go func() {
		identity, attachErr := factory.Attach(ctx, senderChannel)
		senderResult <- struct {
			identity session.LaneIdentity
			err      error
		}{identity: identity, err: attachErr}
	}()
	receiverAdmission, receiverErr := receiver.AttachLane(ctx, grant, receiverChannel, transferlanes.RouteDirect)
	senderAttached := <-senderResult
	if receiverErr != nil || senderAttached.err != nil {
		t.Fatalf("attach ambiguous replay lane: receiver=%v sender=%v", receiverErr, senderAttached.err)
	}
	if receiverAdmission.Lane != senderAttached.identity {
		t.Fatalf("ambiguous replay lane identity receiver=%+v sender=%+v", receiverAdmission.Lane, senderAttached.identity)
	}
	return receiverAdmission.Lane, receiverChannel
}

func assertPeerReplayEvent(
	t *testing.T,
	events <-chan peerReplayEvent,
	wantKind protocolsession.MessageKind,
	wantOperation protocolsession.OperationID,
) {
	t.Helper()
	select {
	case event := <-events:
		if event.kind != wantKind || event.operationID != wantOperation {
			t.Fatalf(
				"peer event kind=%d operation=%x, want kind=%d operation=%x",
				event.kind, event.operationID, wantKind, wantOperation,
			)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for peer event kind=%d operation=%x", wantKind, wantOperation)
	}
}

func assertPeerReplayCancel(
	t *testing.T,
	cancels <-chan protocolsession.OperationID,
	want protocolsession.OperationID,
) {
	t.Helper()
	select {
	case operationID := <-cancels:
		if operationID != want {
			t.Fatalf("peer cancel operation=%x, want %x", operationID, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for peer cancel operation=%x", want)
	}
}

func assertSiblingSessionHealthy(
	t *testing.T,
	fixture *verticalFixture,
	handlers <-chan *peerReplayHandler,
) {
	t.Helper()
	sender, receiver := connectVerticalPair(t, fixture.senderFactory, fixture.receiverFactory)
	defer sender.Close()
	defer receiver.Close()
	<-handlers
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	grant, err := receiver.RequestLane(ctx, 0)
	if err != nil || grant.OperationID.IsZero() {
		t.Fatalf("sibling ProtocolSession lane request grant=%+v error=%v", grant, err)
	}
}

func peerReplayBody(t *testing.T, value string) []byte {
	t.Helper()
	body, err := protocolsession.EncodeBody(map[uint64]any{0: uint64(1), 1: value})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func (channel *ambiguousObservedChannel) failFirstSend(flag *atomic.Bool) {
	channel.mu.Lock()
	defer channel.mu.Unlock()
	channel.firstFailure = flag
}
