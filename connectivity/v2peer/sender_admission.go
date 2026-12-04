package v2peer

import (
	"context"
	"errors"
	"sync"

	"github.com/fxamacker/cbor/v2"
	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	sendersession "github.com/windshare/windshare/core/session/sendersession"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	transportwebrtc "github.com/windshare/windshare/transport/webrtc"
)

type attemptAdmissionPhase uint8

const (
	attemptAdmissionIdle attemptAdmissionPhase = iota
	attemptAdmissionPending
	attemptAdmissionResolved
	attemptAdmissionClosed
)

// beginAdmission and admissionAtTerminal form the arbitration boundary between
// the core lane registry and transport failures. Once core starts admission, a
// competing terminal must await its result: a successful return means the lane
// is already registered and therefore owns the public attempt terminal.
func (attempt *peerAttempt) beginAdmission(
	parent context.Context,
) (context.Context, bool) {
	attempt.admissionMu.Lock()
	defer attempt.admissionMu.Unlock()
	if attempt.admissionPhase != attemptAdmissionIdle || parent == nil {
		return nil, false
	}
	admissionContext, cancel := context.WithCancelCause(parent)
	attempt.admissionCancel = cancel
	attempt.admissionPhase = attemptAdmissionPending
	return admissionContext, true
}

func (attempt *peerAttempt) resolveAdmission(
	result sendersession.PeerAdmissionResult,
	err error,
) {
	attempt.admissionMu.Lock()
	if attempt.admissionPhase != attemptAdmissionPending {
		attempt.admissionMu.Unlock()
		return
	}
	attempt.admissionResult = attemptEvent{
		kind: attemptAdmission, lane: result.Lane, admission: result, err: err,
	}
	attempt.admissionPhase = attemptAdmissionResolved
	cancel := attempt.admissionCancel
	attempt.admissionCancel = nil
	close(attempt.admissionDone)
	attempt.admissionMu.Unlock()
	if cancel != nil {
		cancel(err)
	}
}

func (attempt *peerAttempt) admissionBegan() bool {
	return attempt.phases.admissionBegan()
}

func (attempt *peerAttempt) authenticatedSettlementBegan() bool {
	return attempt.phases.authenticatedSettlementBegan()
}

func (attempt *peerAttempt) admissionAtTerminal(cause error) (attemptEvent, bool) {
	attempt.admissionMu.Lock()
	switch attempt.admissionPhase {
	case attemptAdmissionIdle:
		attempt.admissionPhase = attemptAdmissionClosed
		attempt.admissionMu.Unlock()
		return attemptEvent{}, false
	case attemptAdmissionClosed:
		attempt.admissionMu.Unlock()
		return attemptEvent{}, false
	case attemptAdmissionResolved:
		result := attempt.admissionResult
		attempt.admissionMu.Unlock()
		return result, true
	case attemptAdmissionPending:
		done := attempt.admissionDone
		cancel := attempt.admissionCancel
		attempt.admissionMu.Unlock()
		if cause == nil {
			cause = context.Canceled
		}
		// Cancellation asks the in-flight core admission to settle; it does not
		// pre-judge that settlement. A core success that races this cancellation
		// is still an already-registered lane and must remain admitted evidence.
		if cancel != nil {
			cancel(cause)
		}
		<-done
		attempt.admissionMu.Lock()
		result := attempt.admissionResult
		attempt.admissionMu.Unlock()
		return result, true
	default:
		attempt.admissionMu.Unlock()
		return attemptEvent{}, false
	}
}

func (execution *attemptExecution) settleAdmissionAtTerminal(
	cause error,
) (bool, bool, error) {
	result, started := execution.attempt.admissionAtTerminal(cause)
	if !started {
		execution.attempt.phases.terminate(cause)
		return false, false, nil
	}
	execution.attempt.recorder.dataChannelOpened(execution.candidateCounts())
	owned, admitted, err := execution.acceptAdmission(result)
	if !owned {
		return false, false, nil
	}
	return true, admitted, err
}

var rejectedOfferIdentityDecoding = func() cbor.DecMode {
	mode, err := cbor.DecOptions{
		DupMapKey:        cbor.DupMapKeyEnforcedAPF,
		IndefLength:      cbor.IndefLengthForbidden,
		TagsMd:           cbor.TagsForbidden,
		MaxNestedLevels:  4,
		MaxArrayElements: 16,
		MaxMapPairs:      16,
	}.DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

// recoverOfferBinding is deliberately narrower than offer decoding. A malformed
// SDP or non-canonical tail still names the browser's evidence identity when the
// frozen version/path/attempt prefix is unambiguous, so that rejection needs its
// one terminal stream even though the offer itself must remain unusable.
func recoverOfferBinding(encoded []byte) (v2signal.Binding, bool) {
	var fields []cbor.RawMessage
	if err := rejectedOfferIdentityDecoding.Unmarshal(encoded, &fields); err != nil || len(fields) < 6 {
		return v2signal.Binding{}, false
	}
	var version uint64
	var pathBytes []byte
	var attemptBytes []byte
	if rejectedOfferIdentityDecoding.Unmarshal(fields[0], &version) != nil ||
		version != v2signal.SignalingSchemaVersion ||
		rejectedOfferIdentityDecoding.Unmarshal(fields[1], &pathBytes) != nil ||
		rejectedOfferIdentityDecoding.Unmarshal(fields[2], &attemptBytes) != nil ||
		len(pathBytes) != v2signal.IdentityBytes || len(attemptBytes) != v2signal.IdentityBytes {
		return v2signal.Binding{}, false
	}
	var binding v2signal.Binding
	copy(binding.PeerPathID[:], pathBytes)
	copy(binding.AttemptID[:], attemptBytes)
	if rejectedOfferIdentityDecoding.Unmarshal(fields[3], &binding.AttemptSequence) != nil ||
		rejectedOfferIdentityDecoding.Unmarshal(fields[4], &binding.PeerSlot) != nil ||
		rejectedOfferIdentityDecoding.Unmarshal(fields[5], &binding.Purpose) != nil {
		return v2signal.Binding{}, false
	}
	if binding.Validate() != nil {
		return v2signal.Binding{}, false
	}
	return binding, true
}

func (attempt *peerAttempt) receiveDataChannel(raw *pion.DataChannel) {
	attempt.ensureCallbackSink().receiveDataChannel(raw)
}

func (sink *senderCallbackSink) receiveDataChannel(raw *pion.DataChannel) {
	if raw == nil {
		sink.push(attemptEvent{
			kind: attemptDataChannel,
			err:  errors.Join(errChannelAdmission, errors.New("peer delivered a nil DataChannel")),
		})
		return
	}
	if sink.dataChannelReceived.Swap(true) {
		// Reject before Pion starts this channel's read loop. Wrapping a duplicate
		// could let an unauthenticated terminal intent make graceful Close wait.
		// Fail the admitted transport directly so an unauthorized extra DataChannel
		// still tears down the lane after this negotiation attempt has exited.
		_ = raw.Close()
		err := errors.Join(transportwebrtc.ErrPeerProtocol, errChannelAdmission, errDuplicatePeerDataChannel)
		if sink.transportFailure != nil {
			sink.transportFailure.fail(err)
		}
		sink.push(attemptEvent{kind: attemptDataChannel, err: err})
		return
	}
	if sink.dataChannels == nil {
		_ = raw.Close()
		sink.push(attemptEvent{kind: attemptDataChannel, err: errors.Join(errChannelAdmission, ErrConfig)})
		return
	}
	// Pion starts the read loop when OnDataChannel returns. Install callbacks
	// within that barrier so an immediate LaneHello survives delayed dispatch.
	channel, err := sink.dataChannels.WrapDataChannel(raw)
	if err != nil || channel == nil {
		if channel != nil {
			_ = channel.Close()
		} else {
			_ = raw.Close()
		}
		sink.push(attemptEvent{kind: attemptDataChannel, err: errors.Join(errChannelAdmission, err)})
		return
	}
	sink.push(attemptEvent{kind: attemptDataChannel, channel: channel})
}

// The attempt has already shut down the peer before abandoning queued channels.
// A queued remote terminal may still be behind ordinary frames; with no lane
// consumer, disposal must drain those frames while joining graceful Close.
func discardUnadoptedPeerChannel(channel PeerDataChannel) {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = channel.Close()
	}()
	for {
		select {
		case <-closed:
			return
		case _, ok := <-channel.Recv():
			if !ok {
				<-closed
				return
			}
		}
	}
}

func (execution *attemptExecution) startDataChannel(channel PeerDataChannel) error {
	if channel == nil {
		return errors.Join(errChannelAdmission, errors.New("peer delivered a nil DataChannel"))
	}
	execution.transport = newOwnedPeerDataChannel(execution.peer, channel)
	execution.channel = execution.transport
	execution.callbackSink.transportFailure.bind(execution.transport)
	openTransition := make(chan struct{})
	execution.openTransition = openTransition
	execution.children.Go(func() {
		execution.attempt.awaitOpenAndAdmit(
			execution.ctx, execution.transport, openTransition, execution.cancelCandidates,
		)
	})
	return nil
}

func (execution *attemptExecution) acceptAdmission(
	event attemptEvent,
) (bool, bool, error) {
	result := event.admission
	admitted := event.err == nil &&
		result.Disposition == sendersession.PeerAdmissionAccepted &&
		result.ResponseDelivery == sendersession.PeerResponseDelivered &&
		result.LaneAttachment == sendersession.PeerLaneAttached &&
		result.Lane.ID != 0 && result.Lane.Epoch != 0
	if !execution.attempt.phases.settleSenderAdmission(result.SettlementBegan, admitted) {
		return false, false, nil
	}
	if result.SettlementBegan {
		if result.GrantOperationID.IsZero() || result.Lane.ID == 0 || result.Lane.Epoch == 0 {
			return true, false, errors.Join(
				errChannelAdmission,
				errors.New("authenticated peer admission returned incomplete identity evidence"),
			)
		}
		execution.attempt.recorder.admissionSettled(result, execution.candidateCounts())
	}
	switch result.Disposition {
	case sendersession.PeerAdmissionRejected:
		if result.Rejection.Code == 0 {
			return true, false, errors.Join(
				errChannelAdmission,
				errors.New("authenticated peer admission omitted its rejection"),
				event.err,
			)
		}
		return true, false, errors.Join(
			&session.LaneRejectedError{Rejection: result.Rejection},
			event.err,
		)
	case sendersession.PeerAdmissionAccepted:
		if !admitted {
			return true, false, errors.Join(errChannelAdmission, event.err)
		}
	case sendersession.PeerAdmissionSilentClose:
		if result.SettlementBegan {
			return true, false, errors.Join(
				errChannelAdmission,
				errors.New("authenticated peer admission returned a silent disposition"),
			)
		}
		return true, false, errors.Join(errChannelAdmission, event.err)
	default:
		return true, false, errors.Join(
			errChannelAdmission,
			errors.New("peer admission returned an unknown disposition"),
			event.err,
		)
	}
	direct := true
	if source, ok := execution.peer.(interface {
		SelectedPair() (pionpeer.PairFacts, bool)
	}); ok {
		if pair, selected := source.SelectedPair(); selected {
			direct = pair.LocalType != "relay" && pair.RemoteType != "relay"
		}
	}
	route := transferlanes.RouteDirect
	if execution.attempt.binding().Purpose == v2signal.TURNRelay {
		route = transferlanes.RouteTURN
		execution.attempt.releaseTURN()
		if onAdmitted := execution.attempt.config.onTURNAdmitted; onAdmitted != nil {
			onAdmitted(
				execution.attempt.binding().PeerPathID,
				senderActiveTURNLane{
					lane:      result.Lane,
					peerSlot:  execution.attempt.binding().PeerSlot,
					serviceID: execution.attempt.config.turnServiceID,
					grantID:   execution.attempt.config.offer.TURNGrantID,
				},
				execution.transport,
			)
		}
	} else {
		execution.attempt.config.factory.native.SetAdmitted([16]byte(execution.attempt.config.session.ProtocolSessionID()), execution.attempt.binding().PeerPathID, direct)
	}
	execution.attempt.recorder.complete(
		SenderAttemptAdmitted, execution.candidateCounts(), SenderAttemptObservation{
			Phase:                SenderAttemptPhaseAdmission,
			GrantOperationID:     result.GrantOperationID,
			Lane:                 &result.Lane,
			Route:                route,
			AdmissionDisposition: SenderAdmissionAccepted,
			ResponseDelivery:     SenderResponseDelivered,
		},
	)
	if old := execution.attempt.config.replacesTURN; old != nil {
		// Core atomically verifies the successor before retiring the exact old epoch.
		// Hand the blocking drain off to the handler so this attempt can exit immediately.
		if retire := execution.attempt.config.retireReplacedTURN; retire != nil {
			retire(*old, result.Lane)
		} else {
			execution.children.Go(func() { execution.attempt.config.session.RetireReplacedLane(*old, result.Lane) })
		}
	}
	return true, true, nil
}

func (attempt *peerAttempt) awaitOpenAndAdmit(
	ctx context.Context,
	channel *ownedPeerDataChannel,
	openTransition chan<- struct{},
	stopLocalCandidates context.CancelFunc,
) {
	// Every exit path must release handlePhaseExpiration's reconciliation barrier
	// even if ctx cancels before Opened completes and Opened fires concurrently.
	finishOpenTransition := sync.OnceFunc(func() { close(openTransition) })
	defer finishOpenTransition()
	if !awaitDataChannelOpen(ctx, channel) {
		if ctx.Err() == nil {
			attempt.push(attemptEvent{
				kind: attemptDataChannelOpen,
				err: errors.Join(
					errChannelAdmission,
					channel.Err(),
					errors.New("peer DataChannel closed before open"),
				),
			})
		}
		return
	}
	phaseContext, transitioned, err := attempt.phases.beginAdmission(ctx)
	if err != nil {
		finishOpenTransition()
		attempt.push(attemptEvent{kind: attemptDataChannelOpen, err: err})
		return
	}
	if !transitioned {
		return
	}
	admissionContext, admitted := attempt.beginAdmission(phaseContext)
	if !admitted {
		return
	}
	// Cancel candidate signaling as soon as admission owns the attempt so an
	// in-flight tail candidate cannot outlive negotiation or compete on relay.
	if stopLocalCandidates != nil {
		stopLocalCandidates()
	}
	finishOpenTransition()
	// One goroutine owns Open and admission publication, so the public phase
	// transition remains ordered even when authenticated settlement is immediate.
	attempt.push(attemptEvent{
		kind: attemptDataChannelOpen, admissionContext: phaseContext,
	})
	if !channel.consume() {
		attempt.resolveAdmission(sendersession.PeerAdmissionResult{}, ErrProtocol)
		return
	}
	result, err := attempt.config.session.AdmitPeerChannel(
		admissionContext,
		channel,
		sendersession.PeerAdmissionControlFunc(func(
			operationID protocolsession.OperationID,
			lane session.LaneIdentity,
		) bool {
			if !attempt.phases.beginAuthenticatedSettlement() {
				return false
			}
			attempt.recorder.laneHelloAuthenticated(operationID, lane)
			return true
		}),
	)
	attempt.resolveAdmission(result, err)
	attempt.push(attemptEvent{
		kind: attemptAdmission, lane: result.Lane, admission: result, err: err,
	})
}

func awaitDataChannelOpen(ctx context.Context, channel PeerDataChannel) bool {
	select {
	case <-channel.Opened():
		return true
	default:
	}

	select {
	case <-channel.Opened():
		return true
	case <-ctx.Done():
	case <-channel.Done():
	}

	// Pion may publish Opened and Done in the same scheduler turn. Open is the
	// authoritative admission precondition, so a completed Opened signal wins
	// over teardown when both are observable.
	select {
	case <-channel.Opened():
		return true
	default:
		return false
	}
}
