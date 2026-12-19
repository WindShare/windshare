package v2peer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/turnsession"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func (handler *senderHandler) runSessionControls(ctx context.Context) func() {
	child, cancel := context.WithCancel(ctx)
	var work sync.WaitGroup
	handler.session.SetTURNControlHandler(func(_ context.Context, body []byte) error {
		return handler.turn.Handle(child, body, handler.session.SendTURNControl)
	})
	handler.session.SetPeerPathControlHandler(func(_ context.Context, body []byte) error {
		handler.factory.native.ApplyControl([16]byte(handler.session.ProtocolSessionID()), body)
		return nil
	})
	work.Go(func() {
		handler.factory.native.RunSession(child, [16]byte(handler.session.ProtocolSessionID()), handler.session.SendPeerPathControl)
	})
	return func() {
		cancel()
		handler.session.SetTURNControlHandler(nil)
		handler.turn.Close()
		work.Wait()
		handler.session.SetPeerPathControlHandler(nil)
	}
}

// A TURN renewal can overlap a still-open predecessor lane on the same path.
// Track only the lightweight lane replacement state independently of peerAttempt
// so admitted attempts can exit immediately without keeping goroutines alive.
type senderActiveTURNLane struct {
	lane      session.LaneIdentity
	peerSlot  uint8
	serviceID string
	grantID   protocolsession.TURNGrantID
}

type senderTURNPath struct {
	current, draining *senderActiveTURNLane
}

func (path senderTURNPath) renewalPredecessor(offer v2signal.Offer, serviceID string) (*session.LaneIdentity, bool) {
	if path.current == nil {
		return nil, true
	}
	if path.draining != nil || offer.Binding.Purpose != v2signal.TURNRelay ||
		path.current.peerSlot != offer.Binding.PeerSlot || path.current.serviceID != serviceID ||
		path.current.grantID == offer.TURNGrantID {
		return nil, false
	}
	lane := path.current.lane
	return &lane, true
}

func (handler *senderHandler) claimRejectedOffer(
	operation protocolsession.OperationID,
	binding v2signal.Binding,
) evidenceClaim {
	if binding.Validate() != nil {
		return evidenceClaim{}
	}
	handler.mu.Lock()
	defer handler.mu.Unlock()
	handler.expireRetiredLocked(handler.factory.now())
	active := handler.inFlight[binding.PeerPathID]
	activeBinding := active != nil && active.binding() == binding
	claim := handler.claimEvidenceLocked(operation, binding)
	if activeBinding {
		// An active recorder owns this identity. Reserving a missing claim repairs
		// focused harness state without publishing a competing sideSequence=1.
		claim.acquired = false
		return claim
	}
	if handler.attempts[operation] != nil {
		// Reusing an operation with a new binding is still the first rejection of
		// that distinct evidence identity, even though it also stops the collision.
		return claim
	}
	if claim.capacity {
		return claim
	}
	_, retiredOperation := handler.retiredOperations[operation]
	_, retiredBindingExists := handler.retiredBindings[binding]
	if retiredOperation || retiredBindingExists {
		return claim
	}
	if handler.stopping {
		return claim
	}
	if len(handler.attempts)+len(handler.retiredBindings) >= handler.factory.maxRetiredBindings {
		blockedUntil := handler.factory.now().Add(handler.factory.retiredBindingTTL)
		if handler.replayBlockedUntil.Before(blockedUntil) {
			handler.replayBlockedUntil = blockedUntil
		}
		return claim
	}
	retired := retiredBinding{
		operation: operation, binding: binding,
		expiresAt: handler.factory.now().Add(handler.factory.retiredBindingTTL),
	}
	handler.retiredOperations[operation] = retired
	handler.retiredBindings[binding] = retired
	return claim
}

func (handler *senderHandler) startAttempt(
	ctx context.Context,
	op protocolsession.Operation,
	offer v2signal.Offer,
) error {
	operation := op.ID()
	var capacityBoundary *v2signal.Binding
	var grant turnsession.OfferGrant
	authorized := true
	if offer.Binding.Purpose == v2signal.TURNRelay {
		grant, authorized = handler.turn.BindOffer(offer.TURNGrantID)
	}
	handler.mu.Lock()
	defer func() {
		handler.mu.Unlock()
		if capacityBoundary != nil {
			handler.emitRejectedOfferTerminal(*capacityBoundary, senderPathCapacityFailure())
		}
	}()
	if handler.stopping {
		return context.Canceled
	}
	if offer.Binding.Purpose != v2signal.TURNRelay && handler.factory.native.Retired([16]byte(handler.session.ProtocolSessionID()), offer.Binding.PeerPathID) {
		return ErrPeerPathRetired
	}
	handler.expireRetiredLocked(handler.factory.now())
	if handler.factory.now().Before(handler.replayBlockedUntil) {
		return ErrReplayCapacity
	}
	if _, exists := handler.attempts[operation]; exists {
		return errors.Join(ErrProtocol, errors.New("peer offer operation was repeated"))
	}
	if _, exists := handler.retiredOperations[operation]; exists {
		return errors.Join(ErrProtocol, errors.New("retired peer offer operation was repeated"))
	}
	if _, exists := handler.retiredBindings[offer.Binding]; exists {
		return errors.Join(ErrProtocol, v2signal.ErrSignalBinding)
	}
	if handler.evidenceAuthority.claimed(offer.Binding) {
		return errors.Join(ErrProtocol, v2signal.ErrSignalBinding)
	}
	if !authorized {
		return turnsession.ErrUnknownGrant
	}
	var previousLane *session.LaneIdentity
	pathID := offer.Binding.PeerPathID
	if _, negotiating := handler.inFlight[pathID]; negotiating {
		return ErrAttemptCapacity
	}
	if turnPath, hasTURN := handler.turnPaths[pathID]; hasTURN {
		var ok bool
		previousLane, ok = turnPath.renewalPredecessor(offer, grant.ServiceID())
		if !ok {
			return ErrAttemptCapacity
		}
	}
	if len(handler.inFlight) >= SenderMaxActivePeerAttemptsPerSession {
		return ErrAttemptCapacity
	}
	// Detailed retired operations are dispensable once the path boundary has
	// advanced. Removing them does not make any old sequence admissible again.
	for operation, retired := range handler.retiredOperations {
		if retired.binding.PeerPathID == offer.Binding.PeerPathID {
			delete(handler.retiredOperations, operation)
			delete(handler.retiredBindings, retired.binding)
		}
	}
	// Every admitted attempt must be able to leave a replay tombstone. Reserving
	// that budget up front avoids a security-sensitive eviction race at teardown.
	if len(handler.attempts)+len(handler.retiredBindings) >= handler.factory.maxRetiredBindings {
		return ErrReplayCapacity
	}
	attempt := newPeerAttempt(peerAttemptConfig{
		factory: handler.factory, session: handler.session,
		operation: op, offer: offer,
		onTURNAdmitted:     handler.recordAdmittedTURN,
		retireReplacedTURN: handler.scheduleRetireReplacedLane,
		onDone:             handler.attemptDone, turnServiceID: grant.ServiceID(), replacesTURN: previousLane,
	})
	claim := handler.claimEvidenceLocked(operation, offer.Binding)
	if claim.capacity {
		if claim.acquired {
			binding := offer.Binding
			capacityBoundary = &binding
		}
		return ErrPeerPathCapacity
	}
	if !claim.acquired {
		return errors.Join(ErrProtocol, v2signal.ErrSignalBinding)
	}
	handler.attempts[operation] = attempt
	handler.inFlight[pathID] = attempt
	handler.work.Add(1)
	attempt.start(ctx, &handler.work, grant)
	return nil
}

func (handler *senderHandler) acceptCandidate(
	operation protocolsession.OperationID,
	candidate v2signal.Candidate,
) error {
	handler.mu.Lock()
	handler.expireRetiredLocked(handler.factory.now())
	attempt := handler.attempts[operation]
	retired, isRetired := handler.retiredOperations[operation]
	pastBoundary := handler.evidenceAuthority.claimed(candidate.Binding)
	handler.mu.Unlock()
	if attempt != nil {
		if err := attempt.binding().RequireSame(candidate.Binding); err != nil {
			return errors.Join(ErrProtocol, err)
		}
		_, err := attempt.remoteCandidate(candidate)
		return err
	}
	if isRetired {
		if err := retired.binding.RequireSame(candidate.Binding); err != nil {
			return errors.Join(ErrProtocol, err)
		}
		return nil
	}
	if pastBoundary {
		return nil
	}
	return errors.Join(ErrProtocol, errors.New("peer candidate has no offer operation"))
}

func (handler *senderHandler) cancelAttempt(
	ctx context.Context,
	operation protocolsession.OperationID,
) error {
	if attempt := handler.lookupAttempt(operation); attempt != nil {
		return attempt.cancelOperation(ctx)
	}
	return nil
}

func (handler *senderHandler) retireAttemptSignaling(
	ctx context.Context,
	operation protocolsession.OperationID,
) error {
	if attempt := handler.lookupAttempt(operation); attempt != nil {
		return attempt.retireSignaling(ctx)
	}
	return nil
}

func (handler *senderHandler) lookupAttempt(
	operation protocolsession.OperationID,
) *peerAttempt {
	handler.mu.Lock()
	handler.expireRetiredLocked(handler.factory.now())
	attempt := handler.attempts[operation]
	handler.mu.Unlock()
	return attempt
}

func (handler *senderHandler) recordAdmittedTURN(
	pathID v2signal.PeerPathID,
	entry senderActiveTURNLane,
	transport *ownedPeerDataChannel,
) {
	handler.mu.Lock()
	if handler.stopping {
		handler.mu.Unlock()
		return
	}
	if !transport.setOnClosed(func() {
		handler.turnLaneClosed(pathID, entry.lane)
	}) {
		handler.mu.Unlock()
		return
	}
	path := handler.turnPaths[pathID]
	path.draining = path.current
	copied := entry
	path.current = &copied
	handler.turnPaths[pathID] = path
	handler.mu.Unlock()
}

func (handler *senderHandler) turnLaneClosed(
	pathID v2signal.PeerPathID,
	lane session.LaneIdentity,
) {
	handler.mu.Lock()
	defer handler.mu.Unlock()
	path, exists := handler.turnPaths[pathID]
	if !exists {
		return
	}
	switch {
	case path.current != nil && path.current.lane == lane:
		path.current = path.draining
		path.draining = nil
	case path.draining != nil && path.draining.lane == lane:
		path.draining = nil
	default:
		return
	}
	if path.current == nil {
		delete(handler.turnPaths, pathID)
	} else {
		handler.turnPaths[pathID] = path
	}
}

func (handler *senderHandler) scheduleRetireReplacedLane(
	previous, successor session.LaneIdentity,
) {
	handler.mu.Lock()
	if handler.stopping {
		handler.mu.Unlock()
		return
	}
	// Caller is an active attempt still counted in handler.work, so adding to
	// handler.work here cannot race with stopAll's work.Wait().
	handler.work.Add(1)
	handler.mu.Unlock()
	go func() {
		defer handler.work.Done()
		handler.session.RetireReplacedLane(previous, successor)
	}()
}

func (handler *senderHandler) attemptDone(attempt *peerAttempt, result error) {
	if attempt.binding().Purpose == v2signal.TURNRelay {
		handler.observeTURNNegotiation(attempt, result)
	}
	operation := attempt.operationID()
	binding := attempt.binding()
	handler.mu.Lock()
	if handler.attempts[operation] == attempt {
		delete(handler.attempts, operation)
		if handler.inFlight[binding.PeerPathID] == attempt {
			delete(handler.inFlight, binding.PeerPathID)
		}
		if !handler.stopping {
			retired := retiredBinding{
				operation: operation,
				binding:   binding,
				expiresAt: handler.factory.now().Add(handler.factory.retiredBindingTTL),
			}
			handler.retiredOperations[operation] = retired
			handler.retiredBindings[binding] = retired
		}
	}
	handler.mu.Unlock()
}

func (handler *senderHandler) claimEvidenceLocked(
	operation protocolsession.OperationID,
	binding v2signal.Binding,
) evidenceClaim {
	return handler.evidenceAuthority.claim(operation, binding)
}

func (handler *senderHandler) expireRetiredLocked(now time.Time) {
	for operation, retired := range handler.retiredOperations {
		if now.Before(retired.expiresAt) {
			continue
		}
		delete(handler.retiredOperations, operation)
		if current, exists := handler.retiredBindings[retired.binding]; exists && current.operation == operation {
			delete(handler.retiredBindings, retired.binding)
		}
	}
}

func (handler *senderHandler) stopAll() {
	handler.mu.Lock()
	handler.stopping = true
	attempts := make([]*peerAttempt, 0, len(handler.attempts))
	for _, attempt := range handler.attempts {
		attempts = append(attempts, attempt)
	}
	handler.mu.Unlock()
	handler.closeInbox()
	for _, attempt := range attempts {
		attempt.stop(context.Canceled)
	}
	handler.ingress.Wait()
	handler.work.Wait()
	handler.mu.Lock()
	clear(handler.attempts)
	clear(handler.inFlight)
	clear(handler.turnPaths)
	handler.evidenceAuthority.reset()
	clear(handler.retiredOperations)
	clear(handler.retiredBindings)
	handler.replayBlockedUntil = time.Time{}
	handler.mu.Unlock()
}

// Close releases session-scoped native connectivity resources after core has
// shut down every admitted lane.
func (handler *senderHandler) Close() {
	if handler == nil {
		return
	}
	handler.closeSessionOnce.Do(func() {
		handler.factory.native.CloseSession([16]byte(handler.session.ProtocolSessionID()))
	})
}

func (handler *senderHandler) closeInbox() {
	handler.inboxMu.Lock()
	if handler.closed {
		handler.inboxMu.Unlock()
		return
	}
	handler.closed = true
	type abandonedOffer struct {
		event   handlerEvent
		failure SenderAttemptFailure
	}
	var abandoned []abandonedOffer
	for {
		select {
		case event := <-handler.events:
			if binding := offerBindingForEvent(event); binding != nil {
				claim := handler.claimRejectedOffer(event.op.ID(), *binding)
				if claim.acquired {
					failure := senderRuntimeStoppedFailure()
					if claim.capacity {
						failure = senderPathCapacityFailure()
					}
					abandoned = append(abandoned, abandonedOffer{event: event, failure: failure})
				}
			}
			if event.completed != nil {
				event.completed <- context.Canceled
			}
		default:
			handler.inboxMu.Unlock()
			for _, abandonedOffer := range abandoned {
				handler.emitUnstartedOfferTerminal(abandonedOffer.event, abandonedOffer.failure)
			}
			return
		}
	}
}

func (attempt *peerAttempt) recordNegotiationDeadlineExpired(err error) {
	if !errors.Is(err, ErrPeerNegotiationTimeout) {
		return
	}
	if phase, ok := attempt.phases.expiredNegotiationPhase(); ok {
		attempt.recorder.phaseDeadlineExpired(phase)
	}
}

func (attempt *peerAttempt) prepareNativeAttempt(ctx context.Context, request nativepeer.AttemptRequest) (*nativepeer.PreparedAttempt, error) {
	var prepared *nativepeer.PreparedAttempt
	err := attempt.phases.prepareResources(ctx, func(resourceContext context.Context) error {
		var prepareErr error
		prepared, prepareErr = attempt.config.factory.native.PrepareAttempt(resourceContext, request)
		return prepareErr
	})
	if err == nil {
		return prepared, nil
	}
	prepared.Close()
	if errors.Is(err, ErrPeerResourcePreparationTimeout) {
		attempt.recorder.phaseDeadlineExpired(PeerAttemptPhaseResources)
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(err, socketauthority.ErrCapacity) {
		err = cause
	}
	attempt.recordNegotiationDeadlineExpired(err)
	return nil, err
}

func (attempt *peerAttempt) run(ctx context.Context, grant turnsession.OfferGrant) error {
	attempt.recorder.begin()
	// The received offer already owns its preparation window. Capacity waiting
	// and answer construction share this one deadline; a grant cannot restart it.
	attempt.phases.staged = attempt.config.factory.peerConnections == nil
	negotiationContext, err := attempt.phases.beginNegotiation(ctx)
	if err != nil {
		return attempt.finish(ctx, err, nil, false)
	}
	defer attempt.phases.terminate(nil)
	attempt.recorder.negotiationDeadlineArmed()
	request := nativepeer.AttemptRequest{Configuration: attempt.config.factory.configuration, ProtocolSessionID: [16]byte(attempt.config.session.ProtocolSessionID()), Binding: attempt.binding()}
	var prepared *nativepeer.PreparedAttempt
	if attempt.binding().Purpose != v2signal.TURNRelay && attempt.config.factory.peerConnections == nil {
		prepared, err = attempt.prepareNativeAttempt(negotiationContext, request)
		if err != nil {
			return attempt.finish(ctx, errors.Join(ErrNegotiation, err), nil, false)
		}
		defer prepared.Close()
	}
	var peer PeerConnection
	switch {
	case attempt.binding().Purpose == v2signal.TURNRelay:
		peer, err = attempt.openTURN(negotiationContext, request, grant)
		if attempt.releaseTURN != nil {
			defer attempt.releaseTURN()
		}
	case attempt.config.factory.peerConnections != nil:
		peer, err = attempt.config.factory.peerConnections.NewPeerConnection(negotiationContext, request)
	default:
		connection, startErr := prepared.Start(negotiationContext)
		err = startErr
		if connection != nil {
			peer = connection
		}
	}
	if err != nil || peer == nil {
		if cause := context.Cause(negotiationContext); cause != nil {
			err = cause
		}
		attempt.recordNegotiationDeadlineExpired(err)
		var cleanup error
		if peer != nil {
			cleanup = peer.Close()
		}
		attempt.phases.terminate(errors.Join(ErrNegotiation, err))
		return attempt.finish(ctx, errors.Join(ErrNegotiation, err), cleanup, false)
	}
	execution := newAttemptExecution(attempt, ctx, peer)
	execution.phaseContext = negotiationContext
	execution.registerCallbacks()
	result := execution.negotiate()
	if result == nil {
		result = execution.runEvents()
	} else {
		attempt.recordNegotiationDeadlineExpired(result)
	}
	cleanup := execution.close(result)
	return attempt.finish(ctx, result, cleanup, execution.operationCanceled)
}

type evidenceClaim struct{ acquired, capacity bool }

const minimumPeerPaths = 1

// The bounded watermark is per stable path, never per attempt. A new path that
// exceeds membership cannot poison already admitted paths or the file session.
type senderEvidenceAuthority struct {
	maximumPaths int
	claims       map[v2signal.Binding]protocolsession.OperationID
	latest       map[v2signal.PeerPathID]v2signal.Binding
}

func newSenderEvidenceAuthority(maximumPaths int) senderEvidenceAuthority {
	return senderEvidenceAuthority{
		maximumPaths: maximumPaths,
		claims:       make(map[v2signal.Binding]protocolsession.OperationID),
		latest:       make(map[v2signal.PeerPathID]v2signal.Binding),
	}
}

func (a *senderEvidenceAuthority) claim(operation protocolsession.OperationID, binding v2signal.Binding) evidenceClaim {
	if a == nil || binding.Validate() != nil {
		return evidenceClaim{}
	}
	previous, exists := a.latest[binding.PeerPathID]
	if exists {
		if binding.AttemptSequence <= previous.AttemptSequence {
			return evidenceClaim{}
		}
		delete(a.claims, previous)
	} else if len(a.latest) >= a.maximumPaths {
		return evidenceClaim{capacity: true}
	}
	a.latest[binding.PeerPathID] = binding
	a.claims[binding] = operation
	return evidenceClaim{acquired: true}
}

func (a *senderEvidenceAuthority) claimed(binding v2signal.Binding) bool {
	if a == nil {
		return false
	}
	latest, exists := a.latest[binding.PeerPathID]
	return exists && binding.AttemptSequence <= latest.AttemptSequence
}

func (a *senderEvidenceAuthority) reset() {
	if a != nil {
		clear(a.claims)
		clear(a.latest)
	}
}

func (a *senderEvidenceAuthority) retainedIdentityCount() int {
	if a == nil {
		return 0
	}
	return len(a.latest)
}
