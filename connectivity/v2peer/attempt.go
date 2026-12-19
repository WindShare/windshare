package v2peer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/windshare/windshare/connectivity/turnsession"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/v2peer/internal/candidatewriter"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
)

const (
	attemptEventReserve    = 16
	failureDeliveryTimeout = 2 * time.Second

	peerNegotiationFailureMessage = "Peer negotiation failed"
	peerCapacityFailureMessage    = "Peer connection resources are busy"
	peerTimeoutFailureMessage     = "Peer negotiation timed out"
	peerCandidateFailureMessage   = "ICE candidate exchange failed"
	peerCandidateLimitMessage     = "ICE candidate limit exceeded"
	peerAdmissionFailureMessage   = "Peer channel admission failed"
	peerAttemptCancelledMessage   = "Peer attempt was cancelled"
	peerRuntimeStoppedMessage     = "Sender peer runtime stopped"
	peerUnexpectedFailureMessage  = "Peer attempt failed unexpectedly"
)

var (
	errCandidateLimit           = errors.New("ICE candidate limit exceeded")
	errChannelAdmission         = errors.New("peer DataChannel admission failed")
	errDuplicatePeerDataChannel = errors.New("peer created more than one DataChannel")
	errAnswerDropped            = errors.New("peer answer operation was retired before delivery")
	errCandidateDropped         = errors.New("peer candidate operation was retired before delivery")
)

type peerOperationRejection struct {
	code    uint16
	message string
	cause   error
}

func (rejection *peerOperationRejection) Error() string { return rejection.message }
func (rejection *peerOperationRejection) Unwrap() error { return rejection.cause }

type peerAttemptConfig struct {
	turnServiceID      string
	replacesTURN       *session.LaneIdentity
	factory            *Factory
	session            sendersession.PeerSession
	operation          protocolsession.Operation
	offer              v2signal.Offer
	onTURNAdmitted     func(v2signal.PeerPathID, senderActiveTURNLane, *ownedPeerDataChannel)
	retireReplacedTURN func(session.LaneIdentity, session.LaneIdentity)
	onDone             func(*peerAttempt, error)
}

type attemptEventKind uint8

const (
	attemptRemoteCandidate attemptEventKind = iota + 1
	attemptLocalCandidate
	attemptDataChannel
	attemptDataChannelOpen
	attemptAdmission
	attemptConnectionFailed
	attemptOperationCanceled
	attemptSignalingRetired
)

type attemptEvent struct {
	kind             attemptEventKind
	candidate        v2signal.Candidate
	channel          PeerDataChannel
	lane             session.LaneIdentity
	admission        sendersession.PeerAdmissionResult
	err              error
	completed        chan struct{}
	admissionContext context.Context
}

// senderCallbackSink decouples long-lived PeerConnection callbacks from the
// negotiation attempt so exiting after admission releases peerAttempt memory
// while post-admission ICE/protocol failures still retire the admitted channel.
type senderCallbackSink struct {
	attempt             atomic.Pointer[peerAttempt]
	dataChannelReceived atomic.Bool
	dataChannels        DataChannelAdapter
	transportFailure    *peerChannelFailure
}

func (sink *senderCallbackSink) push(event attemptEvent) {
	if attempt := sink.attempt.Load(); attempt != nil {
		attempt.push(event)
		return
	}
	if event.channel != nil {
		_ = event.channel.Close()
	}
	if event.completed != nil {
		close(event.completed)
	}
}

func (sink *senderCallbackSink) detach() {
	if sink != nil {
		sink.attempt.Store(nil)
	}
}

type peerAttempt struct {
	releaseTURN func()
	config      peerAttemptConfig
	recorder    *senderAttemptRecorder
	events      chan attemptEvent
	inboxMu     sync.Mutex
	closed      bool

	cancelMu                 sync.Mutex
	cancel                   context.CancelCauseFunc
	operationCancelRequested atomic.Bool
	signalingRetired         atomic.Bool
	done                     chan struct{}

	callbackSinkInit sync.Once
	callbackSink     *senderCallbackSink

	phases          *peerPhaseLifecycle
	admissionMu     sync.Mutex
	admissionPhase  attemptAdmissionPhase
	admissionResult attemptEvent
	admissionDone   chan struct{}
	admissionCancel context.CancelCauseFunc
}

func newPeerAttempt(config peerAttemptConfig) *peerAttempt {
	attempt := &peerAttempt{
		config: config,
		recorder: newSenderAttemptRecorder(
			config.factory, config.session.ProtocolSessionID(), config.offer.Binding, config.operation.ID(),
		),
		events: make(chan attemptEvent, config.factory.maxCandidates*2+attemptEventReserve),
		done:   make(chan struct{}), admissionDone: make(chan struct{}),
		phases: newPeerPhaseLifecycle(
			config.factory.phaseTimers,
			config.factory.negotiationBudget,
			config.factory.admissionBudget,
		),
	}
	attempt.ensureCallbackSink()
	return attempt
}

func (attempt *peerAttempt) ensureCallbackSink() *senderCallbackSink {
	attempt.callbackSinkInit.Do(func() {
		var adapter DataChannelAdapter
		if attempt.config.factory != nil {
			adapter = attempt.config.factory.dataChannels
		}
		sink := &senderCallbackSink{
			dataChannels:     adapter,
			transportFailure: &peerChannelFailure{},
		}
		sink.attempt.Store(attempt)
		attempt.callbackSink = sink
	})
	return attempt.callbackSink
}

func (attempt *peerAttempt) binding() v2signal.Binding { return attempt.config.offer.Binding }

func (attempt *peerAttempt) admitted() bool {
	return attempt.phases != nil && attempt.phases.admitted()
}

func (attempt *peerAttempt) operationID() protocolsession.OperationID {
	return attempt.config.operation.ID()
}

func (attempt *peerAttempt) start(parent context.Context, work *sync.WaitGroup, grant turnsession.OfferGrant) {
	ctx, cancel := context.WithCancelCause(parent)
	attempt.cancelMu.Lock()
	attempt.cancel = cancel
	attempt.cancelMu.Unlock()
	go func() {
		defer work.Done()
		result := attempt.run(ctx, grant)
		attempt.closeInbox()
		cancel(result)
		attempt.config.onDone(attempt, result)
		close(attempt.done)
	}()
}

func (attempt *peerAttempt) stop(reason error) {
	attempt.cancelMu.Lock()
	cancel := attempt.cancel
	attempt.cancelMu.Unlock()
	if cancel != nil {
		cancel(reason)
	}
}

func (attempt *peerAttempt) remoteCandidate(
	candidate v2signal.Candidate,
) (bool, error) {
	attempt.inboxMu.Lock()
	if attempt.closed {
		attempt.inboxMu.Unlock()
		return false, nil
	}
	overflow := false
	select {
	case attempt.events <- attemptEvent{
		kind: attemptRemoteCandidate, candidate: candidate,
	}:
	default:
		overflow = true
	}
	attempt.inboxMu.Unlock()
	if overflow {
		attempt.stop(ErrEventCapacity)
		return false, ErrEventCapacity
	}
	return true, nil
}

func (attempt *peerAttempt) cancelOperation(ctx context.Context) error {
	// Cancellation must wake capacity/preparation I/O before the event loop
	// exists. Admitted lanes still use the existing settlement arbitration.
	attempt.operationCancelRequested.Store(true)
	attempt.phases.cancelBeforeAdmission(context.Canceled)
	return attempt.pushAndAwait(ctx, attemptOperationCanceled)
}

func (attempt *peerAttempt) retireSignaling(ctx context.Context) error {
	if !attempt.authenticatedSettlementBegan() {
		// A legitimate receiver cannot observe LaneAccept before the sender
		// authenticates LaneHello and begins settlement; treat an earlier
		// retirement claim as a normal cancellation.
		return attempt.cancelOperation(ctx)
	}
	return attempt.pushAndAwait(ctx, attemptSignalingRetired)
}

func (attempt *peerAttempt) pushAndAwait(ctx context.Context, kind attemptEventKind) error {
	completed := make(chan struct{})
	attempt.push(attemptEvent{kind: kind, completed: completed})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-attempt.done:
		return nil
	case <-completed:
		return nil
	}
}

func (attempt *peerAttempt) push(event attemptEvent) {
	attempt.inboxMu.Lock()
	if attempt.closed {
		attempt.inboxMu.Unlock()
		if event.channel != nil {
			_ = event.channel.Close()
		}
		if event.completed != nil {
			close(event.completed)
		}
		return
	}
	overflow := false
	select {
	case attempt.events <- event:
	default:
		overflow = true
	}
	attempt.inboxMu.Unlock()
	if overflow {
		if event.channel != nil {
			_ = event.channel.Close()
		}
		if event.completed != nil {
			close(event.completed)
		}
		attempt.stop(ErrEventCapacity)
	}
}

func (attempt *peerAttempt) closeInbox() {
	attempt.ensureCallbackSink().detach()
	attempt.inboxMu.Lock()
	if attempt.closed {
		attempt.inboxMu.Unlock()
		return
	}
	attempt.closed = true
	attempt.inboxMu.Unlock()
	for {
		select {
		case event := <-attempt.events:
			if event.channel != nil {
				_ = framechannel.CloseAndDrain(event.channel)
			}
			if event.completed != nil {
				close(event.completed)
			}
		default:
			return
		}
	}
}

func (attempt *peerAttempt) finish(
	ctx context.Context,
	primary error,
	cleanup error,
	operationCanceled bool,
) error {
	operationCanceled = operationCanceled || attempt.operationCancelRequested.Load()
	result := errors.Join(primary, cleanup)
	if !attempt.recorder.admitted() {
		attempt.recorder.fail(attemptFailure(result, primary, operationCanceled))
	}
	if cleanup != nil {
		attempt.config.factory.reportDiagnostic(PeerDiagnosticSenderAttempt, PeerDiagnosticCleanupResidue)
	}
	err := attempt.deliverFailure(
		ctx,
		result,
		operationCanceled || attempt.signalingRetired.Load() || errors.Is(primary, errAnswerDropped) || errors.Is(primary, errCandidateDropped),
	)
	// Out-of-band DataChannel settlement (admitted or post-settlement failure)
	// and skipped wire failures do not emit a final OperationError; release the
	// core operation slot locally after deliverFailure has settled so a lost
	// best-effort receiver CANCEL cannot occupy MaxActive indefinitely.
	attempt.config.session.RetirePeerOperation(attempt.config.operation)
	return err
}

type attemptExecution struct {
	attempt *peerAttempt
	ctx     context.Context
	peer    PeerConnection
	channel PeerDataChannel

	children               sync.WaitGroup
	phaseContext           context.Context
	transport              *ownedPeerDataChannel
	callbackSink           *senderCallbackSink
	openTransition         <-chan struct{}
	cancelCandidates       context.CancelFunc
	candidateWriter        *candidatewriter.Writer
	localCandidates        int
	remoteCandidates       int
	localCandidatesStopped bool
	signaling              bool
	operationCanceled      bool
	terminalAuthority      bool
}

func newAttemptExecution(
	attempt *peerAttempt,
	ctx context.Context,
	peer PeerConnection,
) *attemptExecution {
	candidateContext, cancelCandidates := context.WithCancel(ctx)
	execution := &attemptExecution{
		attempt: attempt, ctx: ctx, peer: peer,
		callbackSink: attempt.ensureCallbackSink(), signaling: true,
		cancelCandidates: cancelCandidates,
	}
	execution.candidateWriter = candidatewriter.New(candidateContext, attempt.config.factory.maxCandidates, func(ctx context.Context, body []byte) (bool, error) {
		disposition, err := attempt.config.session.SendPeerControl(ctx, attempt.config.operation, protocolsession.MessagePeerCandidate, body)
		if err == nil && disposition == protocolsession.OperationDrop {
			err = errCandidateDropped
		}
		return err == nil && disposition == protocolsession.OperationDeliver, err
	})
	return execution
}

func (execution *attemptExecution) registerCallbacks() {
	observePeerICE(execution.peer, execution.attempt.phases)
	accept := candidateAdmission(execution.peer, execution.attempt.config.factory.maxCandidates)
	sink := execution.callbackSink
	binding := execution.attempt.binding()
	transportFailure := sink.transportFailure
	handleCandidate := func(candidate *pion.ICECandidate) {
		if !accept(candidate) {
			return
		}
		value := candidate.ToJSON()
		sink.push(attemptEvent{
			kind: attemptLocalCandidate,
			candidate: v2signal.Candidate{
				Binding: binding, Candidate: value.Candidate,
				SDPMid: value.SDPMid, SDPMLineIndex: value.SDPMLineIndex,
				UsernameFragment: value.UsernameFragment,
			},
		})
	}
	execution.peer.OnICECandidate(handleCandidate)
	observeSupplementalCandidates(execution.peer, handleCandidate)
	execution.peer.OnConnectionStateChange(func(state pion.PeerConnectionState) {
		if state == pion.PeerConnectionStateFailed {
			transportFailure.fail(errPeerConnectionFailed)
			sink.push(attemptEvent{
				kind: attemptConnectionFailed, err: errPeerConnectionFailed,
			})
		}
	})
	execution.peer.OnDataChannel(sink.receiveDataChannel)
}

func (execution *attemptExecution) negotiate() error {
	if err := execution.peer.SetRemoteDescription(pion.SessionDescription{
		Type: pion.SDPTypeOffer,
		SDP:  execution.attempt.config.offer.SDP,
	}); err != nil {
		return fmt.Errorf("set remote offer: %w", err)
	}
	answer, err := execution.peer.CreateAnswer(nil)
	if err != nil {
		return fmt.Errorf("create local answer: %w", err)
	}
	execution.attempt.recorder.complete(
		SenderAttemptAnswerCreated, execution.candidateCounts(), SenderAttemptObservation{},
	)
	if err := execution.peer.SetLocalDescription(answer); err != nil {
		return fmt.Errorf("set local answer: %w", err)
	}
	localAnswer := execution.peer.LocalDescription()
	if localAnswer == nil || localAnswer.Type != pion.SDPTypeAnswer {
		return errors.New("PeerConnection did not retain the local answer")
	}
	answerBody, err := v2signal.EncodeAnswer(v2signal.Answer{
		Binding: execution.attempt.binding(), SDP: localAnswer.SDP,
	})
	if err != nil {
		return err
	}
	disposition, err := execution.attempt.config.session.SendPeerControl(
		execution.phaseContext,
		execution.attempt.config.operation,
		protocolsession.MessagePeerAnswer,
		answerBody,
	)
	if err != nil {
		if cause := context.Cause(execution.phaseContext); cause != nil {
			return cause
		}
		return err
	}
	if disposition == protocolsession.OperationDrop {
		return errAnswerDropped
	}
	execution.attempt.recorder.complete(
		SenderAttemptAnswerSent, execution.candidateCounts(), SenderAttemptObservation{},
	)
	return nil
}

func (execution *attemptExecution) close(result error) error {
	if execution.cancelCandidates != nil {
		execution.cancelCandidates()
	}
	execution.candidateWriter.Stop()
	defer execution.candidateWriter.Close()
	execution.callbackSink.detach()
	execution.attempt.stop(result)
	execution.attempt.phases.terminate(result)
	var teardown peerTransportTeardown
	if execution.transport == nil {
		teardown = teardownPeerTransport(execution.peer, nil)
	} else {
		_ = execution.transport.closeIfUnconsumed()
	}
	execution.children.Wait()
	if execution.transport != nil && !execution.attempt.admitted() {
		teardown = execution.transport.teardownSnapshot()
	}
	return teardown.cause()
}

func (execution *attemptExecution) runEvents() error {
	for {
		var terminal bool
		var result error
		select {
		case <-execution.ctx.Done():
			terminal, result = execution.settleLoopTermination(context.Cause(execution.ctx))
		case expiration := <-execution.attempt.phases.expirationEvents():
			terminal, result = execution.handlePhaseExpiration(expiration)
		case delivery := <-execution.candidateWriter.Results():
			terminal, result = execution.settleEventTerminal(false, execution.acceptCandidateDelivery(delivery))
		case event := <-execution.attempt.events:
			done, err := execution.handleEvent(event)
			terminal, result = execution.settleEventTerminal(done, err)
		}
		if terminal {
			return result
		}
	}
}

func (execution *attemptExecution) handlePhaseExpiration(expiration peerPhaseExpiration) (bool, error) {
	// Open and its phase transition are one logical event even when the timer
	// notification is selected first. Reconcile the observable channel state so
	// scheduler ordering cannot turn a timely negotiation into a timeout.
	if expiration.phase.isNegotiationStage() &&
		execution.channel != nil && execution.openTransition != nil {
		select {
		case <-execution.channel.Opened():
			<-execution.openTransition
			return false, nil
		default:
		}
	}
	expired, settling := execution.attempt.phases.expire(expiration)
	if !expired && !settling {
		return false, nil
	}
	execution.attempt.recorder.phaseDeadlineExpired(expiration.phase)
	return execution.settleLoopTermination(expiration.cause)
}

func (execution *attemptExecution) settleLoopTermination(cause error) (bool, error) {
	owned, admitted, admissionErr := execution.settleAdmissionAtTerminal(cause)
	if !owned {
		return true, cause
	}
	if admitted {
		return true, nil
	}
	return true, admissionErr
}

func (execution *attemptExecution) handleEvent(event attemptEvent) (bool, error) {
	switch event.kind {
	case attemptRemoteCandidate:
		return false, execution.addRemoteCandidate(event.candidate)
	case attemptLocalCandidate:
		return false, execution.sendLocalCandidate(event.candidate)
	case attemptDataChannel:
		if event.err != nil {
			return false, event.err
		}
		return false, execution.startDataChannel(event.channel)
	case attemptDataChannelOpen:
		if event.err != nil {
			return true, event.err
		}
		execution.phaseContext = event.admissionContext
		execution.stopLocalCandidates()
		execution.attempt.recorder.dataChannelOpened(execution.candidateCounts())
		return false, nil
	case attemptAdmission:
		owned, _, err := execution.acceptAdmission(event)
		if !owned {
			return false, nil
		}
		execution.stopLocalCandidates()
		execution.terminalAuthority = true
		return true, err
	case attemptConnectionFailed:
		return true, event.err
	case attemptOperationCanceled:
		return execution.cancelOperation(event)
	case attemptSignalingRetired:
		return execution.retireSignaling(event)
	default:
		return true, ErrProtocol
	}
}

func (execution *attemptExecution) settleEventTerminal(done bool, cause error) (bool, error) {
	if !done && cause == nil {
		return false, nil
	}
	if execution.terminalAuthority {
		execution.terminalAuthority = false
		return true, cause
	}
	// Event producers are deliberately not an allow-list of terminal races. Any
	// event that would leave the loop must first settle an in-flight core
	// admission, including signaling errors introduced after DataChannel open.
	owned, _, admissionErr := execution.settleAdmissionAtTerminal(cause)
	if owned {
		return true, admissionErr
	}
	return true, cause
}

func (execution *attemptExecution) addRemoteCandidate(
	candidate v2signal.Candidate,
) error {
	if !execution.signaling {
		return nil
	}
	if execution.remoteCandidates >= execution.attempt.config.factory.maxCandidates {
		return errCandidateLimit
	}
	if err := execution.peer.AddICECandidate(candidateInit(candidate)); err != nil {
		return fmt.Errorf("add remote ICE candidate: %w", err)
	}
	execution.remoteCandidates++
	execution.attempt.recorder.recordCandidateCounts(execution.candidateCounts())
	return nil
}

// Once the DataChannel opens, ICE has already established a working pair.
// Stopping local candidate emission prevents tail candidates from competing
// with lane_attach or catalog responses over a constrained relay lane.
func (execution *attemptExecution) stopLocalCandidates() {
	if execution.localCandidatesStopped {
		return
	}
	execution.localCandidatesStopped = true
	if execution.cancelCandidates != nil {
		execution.cancelCandidates()
	}
	execution.candidateWriter.Stop()
}

func (execution *attemptExecution) localCandidatesClosed() bool {
	if !execution.signaling || execution.localCandidatesStopped {
		return true
	}
	if execution.attempt.admissionBegan() {
		execution.stopLocalCandidates()
		return true
	}
	return false
}

func (execution *attemptExecution) sendLocalCandidate(candidate v2signal.Candidate) error {
	if execution.localCandidatesClosed() {
		return nil
	}
	body, err := v2signal.EncodeCandidate(candidate)
	if err != nil {
		return err
	}
	if err := execution.candidateWriter.Enqueue(body); err != nil {
		if errors.Is(err, candidatewriter.ErrLimit) {
			return errCandidateLimit
		}
		if execution.localCandidatesClosed() {
			return nil
		}
		return err
	}
	return nil
}

func (execution *attemptExecution) acceptCandidateDelivery(delivery candidatewriter.Result) error {
	if !execution.signaling {
		return nil
	}
	if delivery.Delivered && delivery.Err == nil {
		execution.localCandidates++
		execution.attempt.recorder.recordCandidateCounts(execution.candidateCounts())
	}
	if execution.localCandidatesClosed() {
		// Once DataChannel Open enters admission (or local emission stops),
		// stopping the candidate writer or a racing RetireSignaling drop is not
		// a peer failure and must not cancel the admission context.
		return nil
	}
	return delivery.Err
}

func (execution *attemptExecution) candidateCounts() SenderCandidateCounts {
	return SenderCandidateCounts{
		LocalEmitted: uint32(execution.localCandidates), RemoteAccepted: uint32(execution.remoteCandidates),
	}
}

func (execution *attemptExecution) retireSignaling(event attemptEvent) (bool, error) {
	if !execution.attempt.authenticatedSettlementBegan() {
		return execution.cancelOperation(event)
	}
	execution.signaling = false
	execution.stopLocalCandidates()
	if event.completed != nil {
		close(event.completed)
	}
	// Receiver retired peer_offer after observing LaneAccept. Keep the
	// in-flight admission settlement intact without aborting admission.
	execution.attempt.signalingRetired.Store(true)
	return false, nil
}

func (execution *attemptExecution) cancelOperation(event attemptEvent) (bool, error) {
	execution.signaling = false
	execution.stopLocalCandidates()
	if event.completed != nil {
		close(event.completed)
	}
	execution.operationCanceled = true
	owned, admitted, admissionErr := execution.settleAdmissionAtTerminal(context.Canceled)
	if owned {
		execution.terminalAuthority = true
		if admitted {
			return true, nil
		}
		return true, admissionErr
	}
	return true, nil
}

func candidateInit(candidate v2signal.Candidate) pion.ICECandidateInit {
	return pion.ICECandidateInit{
		Candidate: candidate.Candidate, SDPMid: candidate.SDPMid,
		SDPMLineIndex: candidate.SDPMLineIndex, UsernameFragment: candidate.UsernameFragment,
	}
}
