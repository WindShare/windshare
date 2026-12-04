package v2peer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/catalog"
	framechannel "github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/contentflow"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	"github.com/windshare/windshare/internal/testloopback"
	"github.com/windshare/windshare/internal/testrun"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

const (
	v2PeerIntegrationTimeout       = 10 * time.Second
	v2PeerIntegrationMaxCandidates = 16

	senderOfferCreateFailureReason       = "offer_create_failed"
	senderOfferSetLocalFailureReason     = "offer_set_local_failed"
	senderLocalOfferMissingFailureReason = "local_offer_missing"
	senderOfferEncodeFailureReason       = "offer_encode_failed"
	senderOfferMessageFailureReason      = "offer_message_create_failed"
	senderOfferDeliveryFailureReason     = "offer_delivery_failed"
	senderAnswerTimeoutFailureReason     = "answer_timeout"
	senderLaneIdentityFailureReason      = "lane_identity_mismatch"
	senderAdmissionTimeoutFailureReason  = "admission_timeout"
)

type integrationManualPhaseTimer struct {
	ticks   chan time.Time
	stopped atomic.Bool
}

func newIntegrationManualPhaseTimer() *integrationManualPhaseTimer {
	return &integrationManualPhaseTimer{ticks: make(chan time.Time, 1)}
}

func (timer *integrationManualPhaseTimer) C() <-chan time.Time { return timer.ticks }
func (timer *integrationManualPhaseTimer) Stop()               { timer.stopped.Store(true) }

func (timer *integrationManualPhaseTimer) Fire() bool {
	if timer == nil || timer.stopped.Load() {
		return false
	}
	select {
	case timer.ticks <- time.Unix(1, 0):
		return true
	default:
		return false
	}
}

type integrationPhaseTimerRecord struct {
	phase    v2peer.PeerAttemptPhase
	duration time.Duration
	timer    *integrationManualPhaseTimer
}

type integrationPhaseTimerSource struct {
	created chan integrationPhaseTimerRecord
}

func newIntegrationPhaseTimerSource() *integrationPhaseTimerSource {
	return &integrationPhaseTimerSource{created: make(chan integrationPhaseTimerRecord, 16)}
}

func (source *integrationPhaseTimerSource) NewPeerPhaseTimer(
	phase v2peer.PeerAttemptPhase,
	duration time.Duration,
) (v2peer.PeerPhaseTimer, error) {
	timer := newIntegrationManualPhaseTimer()
	source.created <- integrationPhaseTimerRecord{phase: phase, duration: duration, timer: timer}
	return timer, nil
}

func receiveIntegrationPhaseTimer(
	t *testing.T,
	source *integrationPhaseTimerSource,
	wantPhase v2peer.PeerAttemptPhase,
) integrationPhaseTimerRecord {
	t.Helper()
	select {
	case record := <-source.created:
		if record.phase != wantPhase || record.duration != v2PeerIntegrationTimeout {
			t.Fatalf(
				"phase timer = %s/%s, want %s/%s",
				record.phase,
				record.duration,
				wantPhase,
				v2PeerIntegrationTimeout,
			)
		}
		return record
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatalf("phase timer %s was not armed", wantPhase)
		return integrationPhaseTimerRecord{}
	}
}

func requireNoIntegrationPhaseTimer(
	t *testing.T,
	source *integrationPhaseTimerSource,
) {
	t.Helper()
	select {
	case record := <-source.created:
		t.Fatalf("unexpected phase timer armed: %s/%s", record.phase, record.duration)
	default:
	}
}

func receiveIntegrationSignal(t *testing.T, name string, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatalf("%s did not occur", name)
	}
}

type integrationTrackedPeerConnection struct {
	*pion.PeerConnection
	closeCalls atomic.Int32
	closed     chan struct{}
}

func newIntegrationTrackedPeerConnection(
	connection *pion.PeerConnection,
) *integrationTrackedPeerConnection {
	return &integrationTrackedPeerConnection{
		PeerConnection: connection,
		closed:         make(chan struct{}),
	}
}

func (connection *integrationTrackedPeerConnection) Close() error {
	call := connection.closeCalls.Add(1)
	err := connection.PeerConnection.Close()
	if call == 1 {
		close(connection.closed)
	}
	return err
}

type integrationDataChannelScript struct {
	openGate       <-chan struct{}
	physicalOpened chan struct{}
}

type integrationTrackedPeerDataChannel struct {
	v2peer.PeerDataChannel
	visibleOpened <-chan struct{}
	closeCalls    atomic.Int32
	closed        chan struct{}
}

func (channel *integrationTrackedPeerDataChannel) Opened() <-chan struct{} {
	return channel.visibleOpened
}

func (channel *integrationTrackedPeerDataChannel) Close() error {
	call := channel.closeCalls.Add(1)
	err := channel.PeerDataChannel.Close()
	if call == 1 {
		close(channel.closed)
	}
	return err
}

type integrationTrackedDataChannelAdapter struct {
	scripts  chan integrationDataChannelScript
	channels chan *integrationTrackedPeerDataChannel
}

func newIntegrationTrackedDataChannelAdapter() *integrationTrackedDataChannelAdapter {
	return &integrationTrackedDataChannelAdapter{
		scripts:  make(chan integrationDataChannelScript, 8),
		channels: make(chan *integrationTrackedPeerDataChannel, 8),
	}
}

func (adapter *integrationTrackedDataChannelAdapter) WrapDataChannel(
	raw *pion.DataChannel,
) (v2peer.PeerDataChannel, error) {
	underlying, err := transportwebrtc.NewChannel(raw)
	if err != nil {
		return nil, err
	}
	var script integrationDataChannelScript
	select {
	case script = <-adapter.scripts:
	case <-time.After(v2PeerIntegrationTimeout):
		_ = underlying.Close()
		return nil, errors.New("integration DataChannel script was not installed")
	}
	visibleOpened := (<-chan struct{})(underlying.Opened())
	if script.openGate != nil {
		opened := make(chan struct{})
		visibleOpened = opened
		go func() {
			select {
			case <-underlying.Opened():
				if script.physicalOpened != nil {
					close(script.physicalOpened)
				}
			case <-underlying.Done():
				return
			}
			select {
			case <-script.openGate:
				close(opened)
			case <-underlying.Done():
			}
		}()
	}
	channel := &integrationTrackedPeerDataChannel{
		PeerDataChannel: underlying,
		visibleOpened:   visibleOpened,
		closed:          make(chan struct{}),
	}
	adapter.channels <- channel
	return channel, nil
}

func receiveIntegrationPeer(
	t *testing.T,
	created <-chan *integrationTrackedPeerConnection,
) *integrationTrackedPeerConnection {
	t.Helper()
	select {
	case connection := <-created:
		return connection
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatal("real Pion PeerConnection was not created")
		return nil
	}
}

func receiveIntegrationDataChannel(
	t *testing.T,
	adapter *integrationTrackedDataChannelAdapter,
) *integrationTrackedPeerDataChannel {
	t.Helper()
	select {
	case channel := <-adapter.channels:
		return channel
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatal("real Pion DataChannel was not wrapped")
		return nil
	}
}

func requireIntegrationTransportClosedOnce(
	t *testing.T,
	side string,
	peer *integrationTrackedPeerConnection,
	channel *integrationTrackedPeerDataChannel,
) {
	t.Helper()
	receiveIntegrationSignal(t, side+" PeerConnection close", peer.closed)
	receiveIntegrationSignal(t, side+" DataChannel close", channel.closed)
	if peer.closeCalls.Load() != 1 || channel.closeCalls.Load() != 1 {
		t.Fatalf(
			"%s transport close calls peer=%d channel=%d, want 1/1",
			side,
			peer.closeCalls.Load(),
			channel.closeCalls.Load(),
		)
	}
}

func receiveIntegrationAdmissionOutcome(
	t *testing.T,
	outcomes <-chan receiverIntegrationAdmissionOutcome,
) receiverIntegrationAdmissionOutcome {
	t.Helper()
	select {
	case outcome := <-outcomes:
		return outcome
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatal("sender admission settlement did not finish")
		return receiverIntegrationAdmissionOutcome{}
	}
}

func receiveIntegrationFrameChannel(
	t *testing.T,
	name string,
	channels <-chan protocolsession.FrameChannel,
) protocolsession.FrameChannel {
	t.Helper()
	select {
	case channel := <-channels:
		return channel
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatalf("%s channel was not published", name)
		return nil
	}
}

type integrationPeerRecord struct {
	id          protocolsession.OperationID
	active      bool
	contract    protocolsession.OperationContinuationContract
	maxCont     int
	hasMaxCont  bool
	seen        map[[32]byte]struct{}
	requestKind protocolsession.MessageKind
}

type integrationPeerIngress struct {
	mu         sync.Mutex
	classifier protocolsession.OperationContinuationClassifier
	handler    sendersession.PeerHandler
	records    map[protocolsession.OperationID]*integrationPeerRecord
	closed     bool
}

func newIntegrationPeerIngress(
	classifier protocolsession.OperationContinuationClassifier,
	handler sendersession.PeerHandler,
) (*integrationPeerIngress, error) {
	return &integrationPeerIngress{
		classifier: classifier,
		handler:    handler,
		records:    make(map[protocolsession.OperationID]*integrationPeerRecord),
	}, nil
}

func (ingress *integrationPeerIngress) Active(id protocolsession.OperationID) bool {
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	rec := ingress.records[id]
	return rec != nil && rec.active
}

func (ingress *integrationPeerIngress) Current(id protocolsession.OperationID) bool {
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	return ingress.records[id] != nil
}

func (ingress *integrationPeerIngress) RequestKind(id protocolsession.OperationID) (protocolsession.MessageKind, bool) {
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	rec := ingress.records[id]
	if rec == nil {
		return 0, false
	}
	return rec.requestKind, true
}

func (ingress *integrationPeerIngress) PeerAttemptBinding(protocolsession.OperationID) (protocolsession.PeerAttemptBinding, bool) {
	return protocolsession.PeerAttemptBinding{}, false
}

func (ingress *integrationPeerIngress) MaximumContinuations(id protocolsession.OperationID) (int, bool) {
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	rec := ingress.records[id]
	if rec == nil || !rec.hasMaxCont {
		return 0, false
	}
	return rec.maxCont, true
}

func (ingress *integrationPeerIngress) Route(
	ctx context.Context,
	message protocolsession.Message,
) (protocolsession.OperationDisposition, error) {
	operationID, ok := message.OperationID()
	if !ok {
		return protocolsession.OperationDrop, protocolsession.ErrInvalidOperationID
	}
	ingress.mu.Lock()
	if ingress.closed {
		ingress.mu.Unlock()
		return protocolsession.OperationDrop, protocolsession.ErrSessionTerminated
	}
	switch message.Kind() {
	case protocolsession.MessagePeerOffer:
		if _, exists := ingress.records[operationID]; exists {
			ingress.mu.Unlock()
			return protocolsession.OperationDrop, nil
		}
		rec := &integrationPeerRecord{
			id:          operationID,
			active:      true,
			requestKind: message.Kind(),
			seen:        make(map[[32]byte]struct{}),
		}
		if ingress.classifier != nil {
			contract, tracked, err := ingress.classifier.BeginOperationContinuation(message.Kind(), message.Body())
			if err != nil {
				ingress.mu.Unlock()
				return protocolsession.OperationDrop, err
			}
			if tracked && contract != nil {
				rec.contract = contract
				rec.maxCont = contract.MaximumContinuations()
				rec.hasMaxCont = true
			}
		}
		ingress.records[operationID] = rec
		op := protocolsession.NewOperation(rec.id, ingress)
		ingress.mu.Unlock()
		return protocolsession.OperationDeliver, ingress.handler.HandleMessage(ctx, op, message)
	case protocolsession.MessagePeerCandidate:
		rec := ingress.records[operationID]
		if rec == nil || !rec.active {
			ingress.mu.Unlock()
			return protocolsession.OperationDrop, nil
		}
		if rec.contract != nil {
			key, tracked, err := rec.contract.ClassifyOperationContinuation(
				message.Kind(), message.Body(),
			)
			if err != nil {
				ingress.mu.Unlock()
				return protocolsession.OperationDrop, err
			}
			if tracked {
				if _, dup := rec.seen[key]; dup {
					ingress.mu.Unlock()
					return protocolsession.OperationDrop, nil
				}
				if len(rec.seen) >= rec.maxCont {
					ingress.mu.Unlock()
					return protocolsession.OperationDrop, protocolsession.ErrConflictingContinuation
				}
				rec.seen[key] = struct{}{}
			}
		}
		op := protocolsession.NewOperation(rec.id, ingress)
		ingress.mu.Unlock()
		return protocolsession.OperationDeliver, ingress.handler.HandleMessage(ctx, op, message)
	case protocolsession.MessageCancel:
		reason, err := contentflow.DecodeCancelReason(message.Body())
		if err != nil {
			ingress.mu.Unlock()
			return protocolsession.OperationDrop, err
		}
		rec := ingress.records[operationID]
		if rec == nil {
			rec = &integrationPeerRecord{id: operationID}
			ingress.records[operationID] = rec
		} else {
			rec.active = false
		}
		op := protocolsession.NewOperation(rec.id, ingress)
		ingress.mu.Unlock()
		peerReason := sendersession.PeerCancelAborted
		if reason == contentflow.CancelReasonAdmitted {
			peerReason = sendersession.PeerCancelAdmitted
		}
		return protocolsession.OperationDeliver, ingress.handler.Cancel(ctx, op, peerReason)
	default:
		ingress.mu.Unlock()
		return protocolsession.OperationDrop, protocolsession.ErrUnexpectedOperation
	}
}

func (ingress *integrationPeerIngress) Deliver(
	ctx context.Context,
	message protocolsession.Message,
) error {
	disposition, err := ingress.Route(ctx, message)
	if err != nil {
		return err
	}
	if disposition != protocolsession.OperationDeliver {
		return fmt.Errorf("integration peer control disposition %d", disposition)
	}
	return nil
}

func (ingress *integrationPeerIngress) Cancel(
	ctx context.Context,
	operationID protocolsession.OperationID,
) error {
	return ingress.CancelWithReason(ctx, operationID, contentflow.CancelReasonSuperseded)
}

func (ingress *integrationPeerIngress) CancelWithReason(
	ctx context.Context,
	operationID protocolsession.OperationID,
	reason contentflow.CancelReason,
) error {
	body, err := contentflow.EncodeCancelReason(reason)
	if err != nil {
		return err
	}
	message, err := protocolsession.NewMessage(protocolsession.MessageCancel, &operationID, body)
	if err != nil {
		return err
	}
	return ingress.Deliver(ctx, message)
}

func (ingress *integrationPeerIngress) MaximumContinuationsForID(
	operationID protocolsession.OperationID,
) (int, bool) {
	ingress.mu.Lock()
	defer ingress.mu.Unlock()
	rec := ingress.records[operationID]
	if rec == nil || !rec.hasMaxCont {
		return 0, false
	}
	return rec.maxCont, true
}

func (ingress *integrationPeerIngress) Close() {
	if ingress == nil {
		return
	}
	ingress.mu.Lock()
	ingress.closed = true
	clear(ingress.records)
	ingress.mu.Unlock()
}

type integrationPeerSession struct {
	integrationSessionControls
	share     catalog.ShareInstance
	sessionID protocolsession.ProtocolSessionID
	offerer   *pion.PeerConnection
	binding   v2signal.Binding
	operation protocolsession.OperationID

	mu      sync.Mutex
	channel protocolsession.FrameChannel
	failure error
	answer  chan struct{}
	admit   chan session.LaneIdentity
}

func (peer *integrationPeerSession) ShareInstance() catalog.ShareInstance { return peer.share }
func (peer *integrationPeerSession) ProtocolSessionID() protocolsession.ProtocolSessionID {
	return peer.sessionID
}
func (peer *integrationPeerSession) SendPeerControl(
	_ context.Context,
	op protocolsession.Operation,
	kind protocolsession.MessageKind,
	body []byte,
) (protocolsession.OperationDisposition, error) {
	if op.ID() != peer.operation {
		return protocolsession.OperationDrop, errors.New("sender changed the peer operation identity")
	}
	switch kind {
	case protocolsession.MessagePeerAnswer:
		answer, err := v2signal.DecodeAnswer(body)
		if err != nil || answer.Binding != peer.binding {
			return protocolsession.OperationDrop, errors.Join(errors.New("sender answer changed the signaling binding"), err)
		}
		if err := peer.offerer.SetRemoteDescription(pion.SessionDescription{
			Type: pion.SDPTypeAnswer,
			SDP:  answer.SDP,
		}); err != nil {
			return protocolsession.OperationDeliver, err
		}
		close(peer.answer)
		return protocolsession.OperationDeliver, nil
	case protocolsession.MessagePeerCandidate:
		candidate, err := v2signal.DecodeCandidate(body)
		if err != nil || candidate.Binding != peer.binding {
			return protocolsession.OperationDrop, errors.Join(errors.New("sender candidate changed the signaling binding"), err)
		}
		return protocolsession.OperationDeliver, peer.offerer.AddICECandidate(pion.ICECandidateInit{
			Candidate: candidate.Candidate, SDPMid: candidate.SDPMid,
			SDPMLineIndex: candidate.SDPMLineIndex, UsernameFragment: candidate.UsernameFragment,
		})
	default:
		return protocolsession.OperationDrop, fmt.Errorf("unexpected peer control kind %d", kind)
	}
}
func (peer *integrationPeerSession) FailPeerOperation(
	_ context.Context,
	_ protocolsession.Operation,
	_ uint16,
	message string,
) error {
	peer.mu.Lock()
	peer.failure = errors.New(message)
	peer.mu.Unlock()
	return nil
}
func (peer *integrationPeerSession) AdmitPeerChannel(
	ctx context.Context,
	channel protocolsession.FrameChannel,
	control sendersession.PeerAdmissionControl,
) (result sendersession.PeerAdmissionResult, err error) {
	result = sendersession.PeerAdmissionResult{
		Disposition:      sendersession.PeerAdmissionSilentClose,
		ResponseDelivery: sendersession.PeerResponseNotAttempted,
		LaneAttachment:   sendersession.PeerLaneAttachmentNotAttempted,
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = channel.Close()
		}
	}()
	opened, ok := channel.(interface{ Opened() <-chan struct{} })
	if !ok {
		return result, errors.New("peer adapter omitted its open signal")
	}
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case <-opened.Opened():
	}
	if err := channel.Send(ctx, framechannel.Frame("sender-to-browser")); err != nil {
		return result, err
	}
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case frame, ok := <-channel.Recv():
		if !ok || !bytes.Equal(frame, []byte("browser-to-sender")) {
			return result, errors.New("peer FrameChannel changed binary frame delivery")
		}
	}
	lane := session.LaneIdentity{ID: 17, Epoch: 3}
	grantOperation := integrationOperationID(0x7e)
	if !control.BeginAuthenticatedSettlement(grantOperation, lane) {
		return result, context.Canceled
	}
	result = sendersession.PeerAdmissionResult{
		SettlementBegan: true, GrantOperationID: grantOperation, Lane: lane,
		Disposition:      sendersession.PeerAdmissionAccepted,
		ResponseDelivery: sendersession.PeerResponseDelivered,
		LaneAttachment:   sendersession.PeerLaneAttached,
	}
	peer.mu.Lock()
	peer.channel = channel
	peer.mu.Unlock()
	peer.admit <- lane
	transferred = true
	return result, nil
}

func TestV2PeerSenderNegotiatesRealPionDataChannel(t *testing.T) {
	requireLongPionIntegration(t)
	loopback := testloopback.New(t)
	trace := startIntegrationScenario(t, senderRealPionScenario, senderRealPionComponent)
	trace.RequireCleanup(t, "loopback fixture", func(context.Context) error {
		return loopback.Close()
	})
	offererAPI := loopback.NewPionAPI()
	senderAPI := loopback.NewPionAPI()
	offerer, err := offererAPI.NewPeerConnection(pion.Configuration{})
	if err != nil {
		t.Fatalf("create browser-side PeerConnection: %v", err)
	}

	raw, err := offerer.CreateDataChannel(
		transportwebrtc.ChannelLabel,
		transportwebrtc.DefaultDataChannelInit(),
	)
	if err != nil {
		t.Fatalf("create browser-side DataChannel: %v", err)
	}
	browserChannel, err := transportwebrtc.NewChannel(raw)
	if err != nil {
		t.Fatalf("wrap browser-side DataChannel: %v", err)
	}
	share, _ := catalog.ShareInstanceFromBytes(bytes.Repeat([]byte{1}, catalog.IdentityBytes))
	sessionID, _ := protocolsession.ProtocolSessionIDFromBytes(
		bytes.Repeat([]byte{2}, protocolsession.IdentityBytes),
	)
	protocolOperation := protocolsession.OperationID(3)
	binding := v2signal.Binding{AttemptSequence: 1}
	copy(binding.PeerPathID[:], bytes.Repeat([]byte{4}, v2signal.IdentityBytes))
	copy(binding.AttemptID[:], bytes.Repeat([]byte{5}, v2signal.IdentityBytes))
	peer := &integrationPeerSession{
		share: share, sessionID: sessionID, offerer: offerer, binding: binding, operation: protocolOperation,
		answer: make(chan struct{}), admit: make(chan session.LaneIdentity, 1),
	}
	factory, err := v2peer.NewFactory(v2peer.Config{
		Native:        newCapacityNative(t),
		Configuration: pion.Configuration{}, NegotiationBudget: v2PeerIntegrationTimeout, AdmissionBudget: v2PeerIntegrationTimeout,
		MaxCandidates: v2PeerIntegrationMaxCandidates,
		PeerConnections: v2peer.PeerConnectionFactoryFunc(
			func(configuration pion.Configuration) (v2peer.PeerConnection, error) {
				return senderAPI.NewPeerConnection(configuration)
			},
		),
	})
	if err != nil {
		t.Fatalf("create sender peer factory: %v", err)
	}
	handler, err := factory.NewSenderPeerHandler(peer)
	if err != nil {
		t.Fatalf("create sender peer handler: %v", err)
	}
	ingress, err := newIntegrationPeerIngress(factory, handler)
	if err != nil {
		t.Fatalf("create tracked sender peer ingress: %v", err)
	}
	trace.RequireCleanup(t, "sender peer ingress", func(context.Context) error {
		ingress.Close()
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- handler.Run(ctx) }()
	trace.RequireCleanup(t, "sender peer handler", func(context.Context) error {
		cancel()
		return joinIntegrationRoutine(
			"sender peer handler",
			runDone,
			v2PeerIntegrationTimeout,
			func(err error) bool { return errors.Is(err, context.Canceled) },
		)
	})

	remoteCandidates := make(chan pion.ICECandidateInit, 32)
	offerer.OnICECandidate(func(candidate *pion.ICECandidate) {
		if candidate != nil {
			remoteCandidates <- candidate.ToJSON()
		}
	})
	forwardDone := make(chan error, 1)
	startForwarding := make(chan struct{})
	go func() {
		select {
		case <-startForwarding:
		case <-ctx.Done():
			forwardDone <- nil
			return
		}
		for {
			select {
			case <-ctx.Done():
				forwardDone <- nil
				return
			case candidate := <-remoteCandidates:
				body, encodeErr := v2signal.EncodeCandidate(v2signal.Candidate{
					Binding: binding, Candidate: candidate.Candidate, SDPMid: candidate.SDPMid,
					SDPMLineIndex: candidate.SDPMLineIndex, UsernameFragment: candidate.UsernameFragment,
				})
				if encodeErr != nil {
					forwardDone <- encodeErr
					return
				}
				message, messageErr := protocolsession.NewMessage(
					protocolsession.MessagePeerCandidate, &protocolOperation, body,
				)
				if messageErr == nil {
					_, messageErr = ingress.Route(ctx, message)
				}
				if messageErr != nil {
					forwardDone <- messageErr
					return
				}
			}
		}
	}()
	trace.RequireCleanup(t, "browser candidate forwarder", func(context.Context) error {
		cancel()
		return joinIntegrationRoutine(
			"browser candidate forwarder",
			forwardDone,
			v2PeerIntegrationTimeout,
			func(err error) bool { return err == nil },
		)
	})

	peerReadiness := startIntegrationPhase(
		t,
		trace,
		testrun.PeerReadyMilestone,
		nil,
		peerReadinessEvidenceStartFailureReason,
	)
	offer, err := offerer.CreateOffer(nil)
	if err != nil {
		failIntegrationPhase(t, peerReadiness, senderOfferCreateFailureReason, "create browser offer: %v", err)
	}
	if err := offerer.SetLocalDescription(offer); err != nil {
		failIntegrationPhase(
			t,
			peerReadiness,
			senderOfferSetLocalFailureReason,
			"set browser offer: %v",
			err,
		)
	}
	localOffer := offerer.LocalDescription()
	if localOffer == nil {
		failIntegrationPhase(
			t,
			peerReadiness,
			senderLocalOfferMissingFailureReason,
			"browser PeerConnection omitted local offer",
		)
	}
	offerBody, err := v2signal.EncodeOffer(v2signal.Offer{Binding: binding, SDP: localOffer.SDP})
	if err != nil {
		failIntegrationPhase(t, peerReadiness, senderOfferEncodeFailureReason, "encode browser offer: %v", err)
	}
	offerMessage, err := protocolsession.NewMessage(
		protocolsession.MessagePeerOffer, &protocolOperation, offerBody,
	)
	if err != nil {
		failIntegrationPhase(
			t,
			peerReadiness,
			senderOfferMessageFailureReason,
			"create peer offer message: %v",
			err,
		)
	}
	if err := ingress.Deliver(ctx, offerMessage); err != nil {
		failIntegrationPhase(
			t,
			peerReadiness,
			senderOfferDeliveryFailureReason,
			"deliver peer offer: %v",
			err,
		)
	}
	close(startForwarding)

	select {
	case <-peer.answer:
	case <-time.After(v2PeerIntegrationTimeout):
		failIntegrationPhase(
			t,
			peerReadiness,
			senderAnswerTimeoutFailureReason,
			"sender did not return a Pion answer",
		)
	}
	if err := peerReadiness.Succeed(nil); err != nil {
		t.Fatalf("record sender peer readiness: %v", err)
	}
	browserExchangeDone := make(chan struct{})
	var browserExchangeErr error
	go func() {
		defer close(browserExchangeDone)
		select {
		case <-ctx.Done():
			browserExchangeErr = ctx.Err()
			return
		case <-browserChannel.Opened():
		}
		select {
		case <-ctx.Done():
			browserExchangeErr = ctx.Err()
		case frame, ok := <-browserChannel.Recv():
			if !ok || !bytes.Equal(frame, []byte("sender-to-browser")) {
				browserExchangeErr = errors.New("browser received the wrong peer frame")
				return
			}
			browserExchangeErr = browserChannel.Send(ctx, framechannel.Frame("browser-to-sender"))
		}
	}()
	trace.RequireCleanup(t, "browser frame exchange", func(context.Context) error {
		cancel()
		return joinIntegrationSignal(
			"browser frame exchange",
			browserExchangeDone,
			v2PeerIntegrationTimeout,
			func() error {
				if errors.Is(browserExchangeErr, context.Canceled) {
					return nil
				}
				return browserExchangeErr
			},
		)
	})
	// Retire the browser channel before canceling the handler context; otherwise
	// remote teardown can win the close race and hide whether local close worked.
	trace.RequireCleanup(t, "browser frame channel", func(context.Context) error {
		return browserChannel.Close()
	})

	laneAdoption := startIntegrationPhase(
		t,
		trace,
		testrun.LaneAdoptedMilestone,
		nil,
		laneAdoptionEvidenceStartFailureReason,
	)
	var admittedLane session.LaneIdentity
	select {
	case admittedLane = <-peer.admit:
		if admittedLane.ID != 17 || admittedLane.Epoch != 3 {
			failIntegrationPhase(
				t,
				laneAdoption,
				senderLaneIdentityFailureReason,
				"admitted lane = %#v",
				admittedLane,
			)
		}
	case <-time.After(v2PeerIntegrationTimeout):
		failIntegrationPhase(
			t,
			laneAdoption,
			senderAdmissionTimeoutFailureReason,
			"real Pion DataChannel was not admitted",
		)
	}
	if err := laneAdoption.Succeed(integrationLaneContext{
		LaneID: admittedLane.ID, LaneEpoch: admittedLane.Epoch,
	}); err != nil {
		t.Fatalf("record sender lane adoption: %v", err)
	}
	select {
	case <-browserExchangeDone:
		if browserExchangeErr != nil {
			t.Fatalf("peer FrameChannel exchange: %v", browserExchangeErr)
		}
	case <-time.After(v2PeerIntegrationTimeout):
		t.Fatal("browser frame exchange did not stop")
	}
	peer.mu.Lock()
	failure := peer.failure
	peer.mu.Unlock()
	if failure != nil {
		t.Fatalf("sender reported peer failure: %v", failure)
	}

	if err := ingress.Cancel(ctx, protocolOperation); err != nil {
		t.Fatalf("cancel signaling operation: %v", err)
	}
	trace.RequireSuccess(t)
}
