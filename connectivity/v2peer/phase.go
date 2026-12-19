package v2peer

import (
	"context"
	"errors"
	"sync"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/core/framechannel"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const (
	PeerSignalingPreparationBudget     = 10 * time.Second
	PeerAnswerPreparationReserve       = 2 * time.Second
	PeerICECheckingBudget              = 32 * time.Second
	PeerDataChannelEstablishmentBudget = 15 * time.Second
	PeerCheckingOpportunity            = PeerSignalingPreparationBudget + PeerICECheckingBudget
	// Providers without observable stage boundaries retain the complete checking
	// opportunity under one explicitly negotiation-owned deadline.
	DefaultPeerNegotiationBudget          = PeerCheckingOpportunity + PeerDataChannelEstablishmentBudget
	DefaultPeerAdmissionBudget            = 20 * time.Second
	MinimumLaneGrantCompletionMargin      = 5 * time.Second
	MaximumPeerAdmissionBudget            = protocolsession.LaneGrantTTL - MinimumLaneGrantCompletionMargin
	SenderMaxActivePeerAttemptsPerSession = 8
	SenderMaxPeerPaths                    = 64
)

var (
	ErrPeerNegotiationTimeout         = errors.New("peer negotiation phase timed out")
	ErrPeerResourcePreparationTimeout = errors.New("peer resource preparation timed out")
	ErrPeerAdmissionTimeout           = errors.New("peer lane-admission phase timed out")
)

type PeerAttemptPhase string

const (
	PeerAttemptPhaseNegotiation  PeerAttemptPhase = "negotiation"
	PeerAttemptPhaseAdmission    PeerAttemptPhase = "lane_admission"
	PeerAttemptPhasePreparation  PeerAttemptPhase = "signaling_preparation"
	PeerAttemptPhaseResources    PeerAttemptPhase = "resource_preparation"
	PeerAttemptPhaseChecking     PeerAttemptPhase = "ice_checking"
	PeerAttemptPhaseEstablishing PeerAttemptPhase = "datachannel_establishment"
)

type PeerPhaseTimer interface {
	C() <-chan time.Time
	Stop()
}

type PeerPhaseTimerSource interface {
	NewPeerPhaseTimer(PeerAttemptPhase, time.Duration) (PeerPhaseTimer, error)
}

type systemPeerPhaseTimer struct{ timer *time.Timer }

func (timer systemPeerPhaseTimer) C() <-chan time.Time { return timer.timer.C }

func (timer systemPeerPhaseTimer) Stop() {
	if timer.timer == nil || timer.timer.Stop() {
		return
	}
	select {
	case <-timer.timer.C:
	default:
	}
}

type systemPeerPhaseTimerSource struct{}

func (systemPeerPhaseTimerSource) NewPeerPhaseTimer(
	_ PeerAttemptPhase,
	duration time.Duration,
) (PeerPhaseTimer, error) {
	return systemPeerPhaseTimer{timer: time.NewTimer(duration)}, nil
}

func validPeerPhaseBudgets(negotiation, admission time.Duration) bool {
	return negotiation > 0 && admission > 0 && admission <= MaximumPeerAdmissionBudget
}

// isNegotiationStage identifies the primary negotiation lifecycle phases whose
// deadlines belong to the negotiation window (unstaged or ICE-staged),
// excluding the nested resource-preparation sub-deadline and lane admission.
func (phase PeerAttemptPhase) isNegotiationStage() bool {
	_, ok := phase.negotiationStageBudget(0)
	return ok
}

func (phase PeerAttemptPhase) negotiationStageBudget(unstagedBudget time.Duration) (time.Duration, bool) {
	switch phase {
	case PeerAttemptPhaseNegotiation:
		return unstagedBudget, true
	case PeerAttemptPhasePreparation:
		return PeerSignalingPreparationBudget, true
	case PeerAttemptPhaseChecking:
		return PeerICECheckingBudget, true
	case PeerAttemptPhaseEstablishing:
		return PeerDataChannelEstablishmentBudget, true
	default:
		return 0, false
	}
}

func peerPhaseTimeout(phase PeerAttemptPhase) error {
	switch {
	case phase.isNegotiationStage():
		return ErrPeerNegotiationTimeout
	case phase == PeerAttemptPhaseResources:
		return errors.Join(ErrPeerResourcePreparationTimeout, context.DeadlineExceeded)
	case phase == PeerAttemptPhaseAdmission:
		return ErrPeerAdmissionTimeout
	default:
		return ErrConfig
	}
}

type peerPhaseState uint8

const (
	peerPhaseReserved peerPhaseState = iota
	peerPhaseNegotiating
	peerPhaseAdmissionWaiting
	peerPhaseAdmissionSettling
	peerPhaseAdmitted
	peerPhaseTerminal
)

type peerPhaseExpiration struct {
	phase      PeerAttemptPhase
	generation uint64
	cause      error
}

type peerPhaseDeadline struct {
	timer    PeerPhaseTimer
	cancel   context.CancelCauseFunc
	stopped  chan struct{}
	stopOnce sync.Once
}

func (deadline *peerPhaseDeadline) stopTimer() {
	if deadline == nil {
		return
	}
	deadline.stopOnce.Do(func() {
		close(deadline.stopped)
		deadline.timer.Stop()
	})
}

func (deadline *peerPhaseDeadline) stop(cause error) {
	if deadline == nil {
		return
	}
	deadline.stopTimer()
	if cause == nil {
		cause = context.Canceled
	}
	deadline.cancel(cause)
}

type peerPhaseLifecycle struct {
	staged            bool
	stage             PeerAttemptPhase
	mu                sync.Mutex
	timers            PeerPhaseTimerSource
	negotiationBudget time.Duration
	admissionBudget   time.Duration
	state             peerPhaseState
	enteredAdmission  bool
	settlementBegan   bool
	generation        uint64
	deadline          *peerPhaseDeadline
	resourceDeadline  *peerPhaseDeadline
	pendingExpiration peerPhaseExpiration
	expirationOwned   bool
	expirations       chan peerPhaseExpiration
}

func newPeerPhaseLifecycle(
	timers PeerPhaseTimerSource,
	negotiationBudget time.Duration,
	admissionBudget time.Duration,
) *peerPhaseLifecycle {
	return &peerPhaseLifecycle{
		timers: timers, negotiationBudget: negotiationBudget, admissionBudget: admissionBudget,
		state: peerPhaseReserved, expirations: make(chan peerPhaseExpiration, 2),
	}
}

func (lifecycle *peerPhaseLifecycle) beginNegotiation(
	parent context.Context,
) (context.Context, error) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.state != peerPhaseReserved || parent == nil {
		return nil, ErrConfig
	}
	phase, budget := PeerAttemptPhaseNegotiation, lifecycle.negotiationBudget
	if lifecycle.staged {
		phase, budget = PeerAttemptPhasePreparation, PeerSignalingPreparationBudget
	}
	lifecycle.stage = phase
	ctx, err := lifecycle.armLocked(parent, phase, budget)
	if err != nil {
		lifecycle.state = peerPhaseTerminal
		return nil, err
	}
	lifecycle.state = peerPhaseNegotiating
	return ctx, nil
}

// Resource admission is a cancellable portion of signaling preparation. Its
// earlier deadline leaves delivery time for a typed failure, while successful
// admission leaves the original preparation deadline intact.
func (lifecycle *peerPhaseLifecycle) prepareResources(
	parent context.Context,
	prepare func(context.Context) error,
) (err error) {
	lifecycle.mu.Lock()
	if !lifecycle.staged || lifecycle.state != peerPhaseNegotiating ||
		lifecycle.stage != PeerAttemptPhasePreparation || lifecycle.resourceDeadline != nil || prepare == nil {
		lifecycle.mu.Unlock()
		return ErrConfig
	}
	ctx, deadline, err := lifecycle.newDeadlineLocked(parent, PeerAttemptPhaseResources,
		PeerSignalingPreparationBudget-PeerAnswerPreparationReserve)
	if err != nil {
		lifecycle.mu.Unlock()
		return err
	}
	lifecycle.resourceDeadline = deadline
	lifecycle.mu.Unlock()
	defer func() {
		lifecycle.mu.Lock()
		defer lifecycle.mu.Unlock()
		// Settlement and expiration use the same lock: a queued timer callback
		// cannot cancel resources after their ownership has been transferred.
		cause := context.Cause(ctx)
		if cause != nil && errors.Is(err, ctx.Err()) {
			// Context-aware dependencies may return Err instead of Cause. That
			// cancellation is how this deadline interrupts work, not an owner stop.
			err = cause
		} else {
			err = errors.Join(err, cause)
		}
		deadline.stop(nil)
		lifecycle.resourceDeadline = nil
	}()
	go func() {
		select {
		case <-deadline.timer.C():
			lifecycle.mu.Lock()
			if lifecycle.resourceDeadline == deadline {
				// Native admission also needs the deadline identity to retain its
				// exact socket-capacity decision when the queue wait expires.
				deadline.cancel(peerPhaseTimeout(PeerAttemptPhaseResources))
			}
			lifecycle.mu.Unlock()
		case <-deadline.stopped:
		case <-ctx.Done():
		}
	}()
	return prepare(ctx)
}

func (lifecycle *peerPhaseLifecycle) beginAdmission(
	parent context.Context,
) (context.Context, bool, error) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.state != peerPhaseNegotiating || parent == nil {
		return nil, false, nil
	}
	lifecycle.stopDeadlineLocked(nil)
	ctx, err := lifecycle.armLocked(parent, PeerAttemptPhaseAdmission, lifecycle.admissionBudget)
	if err != nil {
		lifecycle.state = peerPhaseTerminal
		return nil, false, err
	}
	lifecycle.state = peerPhaseAdmissionWaiting
	lifecycle.enteredAdmission = true
	return ctx, true, nil
}

func (lifecycle *peerPhaseLifecycle) beginAuthenticatedSettlement() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.state != peerPhaseAdmissionWaiting {
		return false
	}
	lifecycle.state = peerPhaseAdmissionSettling
	lifecycle.settlementBegan = true
	return true
}

func (lifecycle *peerPhaseLifecycle) settleSenderAdmission(
	settlementBegan bool,
	admitted bool,
) bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	switch {
	case settlementBegan && lifecycle.state != peerPhaseAdmissionSettling:
		return false
	case !settlementBegan && lifecycle.state != peerPhaseAdmissionWaiting:
		return false
	}
	lifecycle.stopDeadlineLocked(nil)
	if admitted {
		lifecycle.state = peerPhaseAdmitted
	} else {
		lifecycle.state = peerPhaseTerminal
	}
	return true
}

func (lifecycle *peerPhaseLifecycle) settleReceiverAdmission(
	settlement receiverAdmissionSettlement,
) bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if settlement.authenticated() {
		// A verified WS2B/WS2N proves the response boundary preceded the
		// cancellation observed by AttachLane, even when delivery to this
		// goroutine loses the scheduler race with the timer event.
		if lifecycle.state != peerPhaseAdmissionWaiting &&
			lifecycle.state != peerPhaseTerminal {
			return false
		}
	} else if settlement != receiverAdmissionUnverified ||
		lifecycle.state != peerPhaseAdmissionWaiting {
		return false
	}
	lifecycle.stopDeadlineLocked(nil)
	if settlement == receiverAdmissionInstalled {
		lifecycle.state = peerPhaseAdmitted
	} else {
		lifecycle.state = peerPhaseTerminal
	}
	return true
}

func (lifecycle *peerPhaseLifecycle) expire(
	expiration peerPhaseExpiration,
) (bool, bool) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if expiration.generation != lifecycle.generation ||
		lifecycle.deadline == nil {
		return false, false
	}
	if lifecycle.pendingExpiration.generation == expiration.generation {
		if lifecycle.expirationOwned {
			return true, false
		}
		if lifecycle.state == peerPhaseAdmissionSettling {
			return false, true
		}
	}
	if expiration.phase != lifecycle.stage ||
		lifecycle.state != peerPhaseNegotiating {
		return false, false
	}
	lifecycle.state = peerPhaseTerminal
	lifecycle.expirationOwned = true
	return true, false
}

func (lifecycle *peerPhaseLifecycle) deadlineFired(expiration peerPhaseExpiration) bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if expiration.generation != lifecycle.generation || lifecycle.deadline == nil {
		return false
	}
	if expiration.phase != PeerAttemptPhaseAdmission {
		if lifecycle.state != peerPhaseNegotiating {
			return false
		}
		lifecycle.pendingExpiration = expiration
		lifecycle.expirationOwned = false
		lifecycle.deadline.cancel(expiration.cause)
		return true
	}
	switch lifecycle.state {
	case peerPhaseAdmissionWaiting:
		lifecycle.pendingExpiration = expiration
		lifecycle.state = peerPhaseTerminal
		lifecycle.expirationOwned = true
		lifecycle.deadline.cancel(expiration.cause)
		return true
	case peerPhaseAdmissionSettling:
		// The timer may cancel I/O, but authenticated settlement retains the
		// public outcome once its synchronous gate has won.
		lifecycle.pendingExpiration = expiration
		lifecycle.expirationOwned = false
		lifecycle.deadline.cancel(expiration.cause)
		return true
	default:
		lifecycle.pendingExpiration = peerPhaseExpiration{}
		return false
	}
}

// An operation can end while capacity acquisition is still blocking, before
// an execution loop can consume its cancellation event. Only pre-admission work
// is cancelled here; authenticated settlement and admitted lanes keep ownership.
func (lifecycle *peerPhaseLifecycle) cancelBeforeAdmission(cause error) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.state != peerPhaseReserved && lifecycle.state != peerPhaseNegotiating {
		return
	}
	lifecycle.state = peerPhaseTerminal
	lifecycle.stopDeadlineLocked(cause)
}

func (lifecycle *peerPhaseLifecycle) terminate(cause error) bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.state == peerPhaseAdmissionSettling {
		if lifecycle.deadline != nil {
			lifecycle.deadline.stop(cause)
		}
		return false
	}
	if lifecycle.state == peerPhaseTerminal {
		lifecycle.stopDeadlineLocked(cause)
		return true
	}
	if lifecycle.state != peerPhaseAdmitted {
		lifecycle.state = peerPhaseTerminal
	}
	lifecycle.stopDeadlineLocked(cause)
	return true
}

func (lifecycle *peerPhaseLifecycle) admitted() bool {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.state == peerPhaseAdmitted
}

// admissionBegan is monotonic once DataChannel Open advances the lifecycle out
// of negotiation: local ICE candidate emission ends at that boundary even when
// the event loop handles a racing candidate event before attemptDataChannelOpen.
func (lifecycle *peerPhaseLifecycle) admissionBegan() bool {
	if lifecycle == nil {
		return false
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.enteredAdmission
}

// authenticatedSettlementBegan is monotonic once BeginAuthenticatedSettlement
// succeeds: a legitimate receiver can only observe LaneAccept after this gate,
// and keeping it true through post-settlement failure avoids misclassifying a
// raced RetireSignaling as an abort.
func (lifecycle *peerPhaseLifecycle) authenticatedSettlementBegan() bool {
	if lifecycle == nil {
		return false
	}
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	return lifecycle.settlementBegan
}

// expiredNegotiationPhase reports the active negotiation stage whose deadline
// fired when negotiation fails before entering the attempt event loop.
func (lifecycle *peerPhaseLifecycle) expiredNegotiationPhase() (PeerAttemptPhase, bool) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if lifecycle.pendingExpiration.generation != 0 &&
		lifecycle.pendingExpiration.phase.isNegotiationStage() {
		return lifecycle.pendingExpiration.phase, true
	}
	return "", false
}

func (lifecycle *peerPhaseLifecycle) expirationEvents() <-chan peerPhaseExpiration {
	if lifecycle == nil {
		return nil
	}
	return lifecycle.expirations
}

func (lifecycle *peerPhaseLifecycle) armLocked(
	parent context.Context,
	phase PeerAttemptPhase,
	budget time.Duration,
) (context.Context, error) {
	ctx, deadline, err := lifecycle.newDeadlineLocked(parent, phase, budget)
	if err != nil {
		return nil, err
	}
	lifecycle.installDeadlineLocked(phase, deadline)
	return ctx, nil
}

func (lifecycle *peerPhaseLifecycle) armStageTimerLocked(
	phase PeerAttemptPhase,
	budget time.Duration,
	cancel context.CancelCauseFunc,
) error {
	timer, err := lifecycle.newTimerLocked(phase, budget)
	if err != nil {
		return err
	}
	lifecycle.installDeadlineLocked(phase, &peerPhaseDeadline{
		timer: timer, cancel: cancel, stopped: make(chan struct{}),
	})
	return nil
}

func (lifecycle *peerPhaseLifecycle) installDeadlineLocked(
	phase PeerAttemptPhase,
	deadline *peerPhaseDeadline,
) {
	timer := deadline.timer
	lifecycle.generation++
	lifecycle.pendingExpiration = peerPhaseExpiration{}
	lifecycle.expirationOwned = false
	expiration := peerPhaseExpiration{
		phase: phase, generation: lifecycle.generation, cause: peerPhaseTimeout(phase),
	}
	lifecycle.deadline = deadline
	go func() {
		select {
		case <-timer.C():
			// Generation ownership is checked under lifecycle.mu so a retired
			// stage timer that raced with observeICE cannot cancel the shared
			// negotiation context.
			if !lifecycle.deadlineFired(expiration) {
				return
			}
			select {
			case lifecycle.expirations <- expiration:
			case <-deadline.stopped:
			}
		case <-deadline.stopped:
		}
	}()
}

func (lifecycle *peerPhaseLifecycle) newTimerLocked(
	phase PeerAttemptPhase,
	budget time.Duration,
) (PeerPhaseTimer, error) {
	if lifecycle.timers == nil || !validPeerPhaseBudgets(
		lifecycle.negotiationBudget, lifecycle.admissionBudget,
	) {
		return nil, ErrConfig
	}
	timer, err := lifecycle.timers.NewPeerPhaseTimer(phase, budget)
	if err != nil || timer == nil {
		return nil, errors.Join(ErrConfig, err)
	}
	return timer, nil
}

func (lifecycle *peerPhaseLifecycle) newDeadlineLocked(
	parent context.Context,
	phase PeerAttemptPhase,
	budget time.Duration,
) (context.Context, *peerPhaseDeadline, error) {
	if parent == nil {
		return nil, nil, ErrConfig
	}
	timer, err := lifecycle.newTimerLocked(phase, budget)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancelCause(parent)
	return ctx, &peerPhaseDeadline{timer: timer, cancel: cancel, stopped: make(chan struct{})}, nil
}

func (lifecycle *peerPhaseLifecycle) stopDeadlineLocked(cause error) {
	if lifecycle.resourceDeadline != nil {
		lifecycle.resourceDeadline.stop(cause)
		lifecycle.resourceDeadline = nil
	}
	if lifecycle.deadline == nil {
		return
	}
	lifecycle.deadline.stop(cause)
	lifecycle.deadline = nil
}

type ownedPeerDataChannel struct {
	PeerDataChannel
	peer peerCloseOwner

	mu       sync.Mutex
	consumed bool
	closed   bool
	onClosed func()
	once     sync.Once
	teardown peerTransportTeardown
}

func newOwnedPeerDataChannel(peer peerCloseOwner, channel PeerDataChannel) *ownedPeerDataChannel {
	return &ownedPeerDataChannel{PeerDataChannel: channel, peer: peer}
}

func (owner *ownedPeerDataChannel) Unwrap() framechannel.Channel {
	if owner == nil {
		return nil
	}
	return owner.PeerDataChannel
}

// setOnClosed registers a one-shot callback invoked after physical transport
// teardown finishes. It returns false if Close has already completed.
func (owner *ownedPeerDataChannel) setOnClosed(fn func()) bool {
	if owner == nil || fn == nil {
		return false
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed {
		return false
	}
	owner.onClosed = fn
	return true
}

func (owner *ownedPeerDataChannel) consume() bool {
	if owner == nil {
		return false
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.consumed {
		return false
	}
	owner.consumed = true
	return true
}

func (owner *ownedPeerDataChannel) closeIfUnconsumed() peerTransportTeardown {
	if owner == nil {
		return peerTransportTeardown{}
	}
	owner.mu.Lock()
	if owner.consumed {
		teardown := owner.teardown
		owner.mu.Unlock()
		return teardown
	}
	owner.consumed = true
	owner.mu.Unlock()
	_ = framechannel.CloseAndDrain(owner)
	return owner.teardownSnapshot()
}

func (owner *ownedPeerDataChannel) Close() error {
	if owner == nil {
		return nil
	}
	owner.once.Do(func() {
		teardown := teardownPeerTransport(owner.peer, owner.PeerDataChannel)
		owner.mu.Lock()
		owner.teardown = teardown
		owner.closed = true
		onClosed := owner.onClosed
		owner.onClosed = nil
		owner.mu.Unlock()
		if onClosed != nil {
			onClosed()
		}
	})
	return owner.teardownSnapshot().cause()
}

func (owner *ownedPeerDataChannel) teardownSnapshot() peerTransportTeardown {
	if owner == nil {
		return peerTransportTeardown{}
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return peerTransportTeardown{
		transitions:       append([]PeerTeardownTransition(nil), owner.teardown.transitions...),
		peerShutdownError: owner.teardown.peerShutdownError,
		channelDrainError: owner.teardown.channelDrainError,
	}
}

// Advancing an observed stage replaces only the active stage timer while
// retaining the single negotiation context for ongoing signaling I/O. Every
// later expiration still cancels that original negotiation context.
func (lifecycle *peerPhaseLifecycle) observeICE(state pion.ICEConnectionState) {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	lifecycle.observeICELocked(state)
}

func (lifecycle *peerPhaseLifecycle) observeICELocked(state pion.ICEConnectionState) {
	if !lifecycle.staged || lifecycle.state != peerPhaseNegotiating || lifecycle.pendingExpiration.generation != 0 {
		return
	}
	var phase PeerAttemptPhase
	var budget time.Duration
	switch {
	case state == pion.ICEConnectionStateChecking && lifecycle.stage == PeerAttemptPhasePreparation:
		phase, budget = PeerAttemptPhaseChecking, PeerICECheckingBudget
	case (state == pion.ICEConnectionStateConnected || state == pion.ICEConnectionStateCompleted) && (lifecycle.stage == PeerAttemptPhasePreparation || lifecycle.stage == PeerAttemptPhaseChecking):
		phase, budget = PeerAttemptPhaseEstablishing, PeerDataChannelEstablishmentBudget
	default:
		return
	}
	previous := lifecycle.deadline
	previous.stopTimer()
	lifecycle.deadline = nil
	if err := lifecycle.armStageTimerLocked(phase, budget, previous.cancel); err != nil {
		previous.stop(err)
		lifecycle.state = peerPhaseTerminal
		return
	}
	lifecycle.stage = phase
}
func observePeerICE(peer any, lifecycle *peerPhaseLifecycle) {
	if observer, ok := peer.(interface {
		OnICEConnectionStateChange(func(pion.ICEConnectionState))
	}); ok {
		observer.OnICEConnectionStateChange(lifecycle.observeICE)
	}
}

func observeSupplementalCandidates(peer any, callback func(*pion.ICECandidate)) {
	if source, ok := peer.(interface {
		OnSupplementalCandidate(func(*pion.ICECandidate))
	}); ok {
		source.OnSupplementalCandidate(callback)
	}
}

func candidateAdmission(peer any, limit int) func(*pion.ICECandidate) bool {
	budget := icepolicy.NewCandidateBudget(limit)
	var mu sync.Mutex
	return func(candidate *pion.ICECandidate) bool {
		if candidate == nil {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		value := candidate.ToJSON().Candidate
		if provenance, ok := peer.(interface{ IsMappedCandidate(string) bool }); ok && provenance.IsMappedCandidate(value) {
			return budget.AcceptMapped(value).Accepted
		}
		return budget.Accept(value).Accepted
	}
}
