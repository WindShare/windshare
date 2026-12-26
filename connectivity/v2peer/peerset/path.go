package peerset

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const MappingOpportunityDelay = 10 * time.Second

// errLaneLost records peerset-level lane loss without coupling transport
// diagnostics into Path.Result(); non-retrying paths exit with a non-nil Cause
// instead of an ambiguous zero Result.
var errLaneLost = errors.New("admitted peer lane lost")

type attemptProgress uint8

const (
	attemptUnstarted attemptProgress = iota
	attemptStarted
	attemptAdmitted
)

type attemptExecution struct {
	result     Result
	progress   attemptProgress
	generation uint64
	preHints   hintSnapshot
}

type attemptOpportunity struct {
	binding           v2signal.Binding
	start             Starter
	close             func()
	networkGeneration uint64
	budget            time.Duration
	refund            func(time.Duration)
}

func (p *Path) run() {
	defer close(p.done)
	defer p.supply.Close()
	maintenance, cancel := context.WithCancel(p.ctx)
	done := make(chan struct{})
	go p.maintainResources(maintenance, done)
	defer func() { cancel(); <-done; p.closeResources() }()

	wave := p.beginWave(false)
	for {
		outcome := p.runWave(wave)
		switch outcome.kind {
		case waveStopped:
			p.finish(outcome.result)
			return
		case waveNetworkChanged:
			wave = p.beginWave(outcome.emitRestart)
		case waveAdmittedEnded:
			wave = p.beginWave(false)
		case waveBrowseDormant:
			if stop := p.awaitContentDemand(); stop != nil {
				p.finish(*stop)
				return
			}
			wave = p.beginWave(false)
		case waveExhausted:
			next, stop := p.waitNextWave(wave)
			if stop != nil {
				p.finish(*stop)
				return
			}
			wave = next
		}
	}
}
func (p *Path) closeResources() {
	revoke, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), 2*time.Second)
	p.sendControl(revoke, protocolsession.PeerPathRevoke)
	cancel()
	if p.config.Native != nil {
		p.config.Native.ClosePath([16]byte(p.key.session), p.key.path)
	}
	p.owner.mu.Lock()
	delete(p.owner.paths, p.key)
	p.slot.Close()
	p.owner.mu.Unlock()
}
func (p *Path) nativeRetired() bool {
	return p.config.Native != nil &&
		p.config.Native.Retired([16]byte(p.key.session), p.key.path)
}

func (p *Path) stopReason() *Result {
	p.mu.Lock()
	demand := p.demand
	retired := p.retired
	p.mu.Unlock()
	return p.stopReasonFor(demand, retired)
}

func (p *Path) stopReasonFor(demand Demand, retired bool) *Result {
	if p.ctx.Err() != nil || demand == NoDemand {
		return &Result{Stopped: true}
	}
	// Check Native.Retired outside p.mu to keep lock ordering consistent across all stop gates.
	if retired || p.nativeRetired() {
		return &Result{Scope: protocolsession.PeerFailurePathTerminal, Cause: ErrPathTerminal}
	}
	return nil
}

// finishStopLocked enforces stop precedence atomically under p.mu against
// concurrent SetDemand; callers must read nativeRetired outside p.mu first.
func (p *Path) finishStopLocked(nativeRetired bool) *Result {
	if p.ctx.Err() != nil || (p.demand != BrowseDemand && p.demand != ContentDemand) {
		result := Result{Stopped: true}
		p.finishLocked(result)
		return &result
	}
	if p.retired || nativeRetired {
		result := Result{Scope: protocolsession.PeerFailurePathTerminal, Cause: ErrPathTerminal}
		p.finishLocked(result)
		return &result
	}
	return nil
}
func (p *Path) freshBinding() (v2signal.Binding, error) {
	ordinal, err := p.slot.Next()
	if err != nil {
		return v2signal.Binding{}, err
	}
	purpose := p.config.Purpose
	if purpose == v2signal.InitialConnectivity && ordinal.Sequence > 1 {
		purpose = v2signal.Recovery
	}
	binding := v2signal.Binding{Purpose: purpose, PeerSlot: ordinal.Slot, PeerPathID: p.key.path, AttemptSequence: ordinal.Sequence}
	p.owner.mu.Lock()
	_, err = io.ReadFull(p.owner.config.Random, binding.AttemptID[:])
	p.owner.mu.Unlock()
	if err != nil || binding.Validate() != nil {
		return binding, errors.Join(ErrConfig, err)
	}
	return binding, nil
}
func isAttemptDeferred(result Result, progress attemptProgress) bool {
	return result.Scope == protocolsession.PeerFailureResourceDeferred ||
		errors.Is(result.Cause, socketauthority.ErrCapacity) ||
		(progress == attemptUnstarted && errors.Is(result.Cause, context.DeadlineExceeded))
}

func (p *Path) shouldAwaitBrowseContent(result Result) bool {
	return p.currentDemand() == BrowseDemand &&
		p.ctx.Err() == nil &&
		result.Scope != protocolsession.PeerFailureSessionTerminal &&
		result.Scope != protocolsession.PeerFailurePathTerminal
}

// Finished prewarm work stays dormant until the same intent acquires content
// demand. This preserves the one speculative attempt without making a slow
// catalog browse permanently disable later direct recovery.
func (p *Path) awaitContentDemand() *Result {
	for {
		nativeRetired := p.ctx.Err() == nil && p.nativeRetired()
		p.mu.Lock()
		if stop := p.finishStopLocked(nativeRetired); stop != nil {
			p.mu.Unlock()
			return stop
		}
		if p.demand == ContentDemand {
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		select {
		case <-p.ctx.Done():
			result := Result{Stopped: true}
			p.finish(result)
			return &result
		case <-p.wake:
		}
	}
}

func (p *Path) executeStart(start Starter, binding v2signal.Binding, opportunity time.Duration, refund func(time.Duration)) attemptExecution {
	return p.executeStartWithGeneration(start, binding, 0, opportunity, refund, nil)
}

func (p *Path) executeStartWithGeneration(start Starter, binding v2signal.Binding, preparedGeneration uint64, opportunity time.Duration, refund func(time.Duration), onAdmitted func()) (exec attemptExecution) {
	started := p.owner.config.Clock.Now()
	charged := false
	settle := func() {
		if !charged {
			charged = true
			refund(p.owner.config.Clock.Now().Sub(started))
		}
	}
	defer settle()
	p.mu.Lock()
	demand := p.demand
	retired := p.retired
	startGeneration := p.networkGeneration
	preStartHints := p.hints.snapshot()
	p.mu.Unlock()
	exec.preHints = preStartHints
	if stop := p.stopReasonFor(demand, retired); stop != nil {
		exec.result, exec.progress = *stop, attemptUnstarted
		return exec
	}
	child, cancel := context.WithCancel(p.ctx)
	defer cancel()
	timer := p.owner.config.Clock.NewTimer(opportunity)
	defer timer.Stop()
	deadline := timer.C()
	// Guard only the synchronous start call with a background watchdog. Once
	// start returns, awaitAttemptAdmission arbitrates deadline vs Done directly
	// so admitting a lane never leaves child canceled behind its back.
	startDone := make(chan struct{})
	watchdogDone := make(chan struct{})
	stopStartWatchdog := sync.OnceFunc(func() {
		close(startDone)
		<-watchdogDone
	})
	go func() {
		defer close(watchdogDone)
		select {
		case <-deadline:
			cancel()
		case <-startDone:
		case <-child.Done():
		}
	}()
	defer stopStartWatchdog()
	attempt, err := start(child, binding)
	stopStartWatchdog()
	if child.Err() != nil {
		if p.ctx.Err() == nil {
			// The attempt spent its opportunity in start() (or returned right as
			// the deadline watchdog fired); settle pre-start hints for a current
			// generation so stale notices cannot bypass post-timeout retry waits.
			exec.generation = p.settleStartedGeneration(binding, preparedGeneration, startGeneration, preStartHints, false)
		}
		p.closeAttempt(attempt)
		exec.result = Result{Cause: context.DeadlineExceeded, Stopped: p.ctx.Err() != nil}
		exec.progress = attemptStarted
		return exec
	}
	if err != nil || attempt == nil {
		if preparedGeneration > 0 {
			exec.generation = preparedGeneration
		} else {
			exec.generation = startGeneration
		}
		exec.result, exec.progress = Result{Cause: err}, attemptStarted
		return exec
	}
	exec.generation = p.settleStartedGeneration(binding, preparedGeneration, startGeneration, preStartHints, true)
	var admittedLane session.LaneIdentity
	var closeReason string
	defer func() {
		p.teardownStartedAttempt(binding, attempt, admittedLane, closeReason, &exec.result)
	}()
	lane, terminal, admitted := p.awaitAttemptAdmission(
		attempt, cancel, deadline, timer.Stop, settle,
	)
	if !admitted {
		exec.result, exec.progress = terminal, attemptStarted
		return exec
	}
	// The attempt has already retired signaling and confirmed an admitted outcome;
	// drop it before long-lived lane supervision so ReceiverAttempt can be reclaimed.
	attempt = nil
	admittedLane = lane
	exec.result, closeReason = p.superviseAdmittedLane(binding, admittedLane, onAdmitted)
	exec.progress = attemptAdmitted
	return exec
}

func (p *Path) settleStartedGeneration(binding v2signal.Binding, preparedGeneration, startGeneration uint64, preStartHints hintSnapshot, activate bool) uint64 {
	activeGen := p.activeStartGeneration(preparedGeneration, startGeneration)
	p.mu.Lock()
	if activate {
		p.binding = binding
		p.activeGeneration = activeGen
	}
	p.recordStartedReplacementLocked(startGeneration, activeGen)
	// Settle hints already covered by this started attempt (same-generation
	// localNetwork, plus pre-start remote/mapping hints captured before
	// start()) so a subsequent failure does not skip backoff, mapping waits,
	// or RefillWindow. Stale-generation attempts leave hints pending because
	// admission entry interrupts them immediately.
	p.hints.settleStarted(preStartHints, activeGen, p.replacedGeneration)
	p.mu.Unlock()
	return activeGen
}

func (p *Path) teardownStartedAttempt(binding v2signal.Binding, attempt Attempt, admittedLane session.LaneIdentity, closeReason string, result *Result) {
	p.mu.Lock()
	// Revoke recovery authority before joining the old provider. A late
	// observation during Close must not restart the next generation.
	p.binding = v2signal.Binding{}
	p.lane = session.LaneIdentity{}
	p.laneDone = nil
	p.activeGeneration = 0
	p.contentRestartLane = session.LaneIdentity{}
	p.mu.Unlock()
	if admittedLane.ID != 0 && p.config.Native != nil {
		// Lane supervision may end before transport teardown releases ICE.
		p.config.Native.SetAdmitted([16]byte(p.key.session), binding, false)
	}
	if attempt != nil {
		p.closeAttempt(attempt)
		// Joining attempt.Close() can surface a raced session-terminal outcome
		// that lost a select race against deadline, wake, or owner cancellation.
		if result.Scope != protocolsession.PeerFailureSessionTerminal {
			outcome := attempt.Outcome()
			if outcome.RequiresSessionClose() || (!result.Stopped && isSessionTerminalOutcome(outcome)) {
				*result = resultFromAttemptOutcome(outcome, p.ctx.Err() != nil)
			}
		}
	} else if admittedLane.ID != 0 && p.config.Content != nil {
		p.config.Content.DetachLane(admittedLane)
	}
	if closeReason != "" {
		p.traceDirectPath(directEventClosed, binding, admittedLane, closeReason)
	}
}

func (p *Path) activeStartGeneration(preparedGeneration, startGeneration uint64) uint64 {
	if leaseGeneration := p.observeLeaseGeneration(); leaseGeneration > 0 {
		return leaseGeneration
	}
	if preparedGeneration > 0 {
		p.advanceNetworkGeneration(preparedGeneration)
		return preparedGeneration
	}
	return startGeneration
}

func (p *Path) awaitAttemptAdmission(
	attempt Attempt,
	cancel context.CancelFunc,
	deadline <-chan time.Time,
	stopTimer func(),
	settle func(),
) (session.LaneIdentity, Result, bool) {
	// Check before entering select so a newer generation or retirement that
	// arrived before or during start() still interrupts even when p.wake was
	// already drained.
	if interrupted, _, _, ok := p.activeInterruption(); ok {
		return session.LaneIdentity{}, interrupted, false
	}
	done := attempt.Done()
	for {
		select {
		case <-p.ctx.Done():
			return session.LaneIdentity{}, Result{Stopped: true}, false
		case <-p.wake:
			if interrupted, _, _, ok := p.activeInterruption(); ok {
				return session.LaneIdentity{}, interrupted, false
			}
		case <-deadline:
			// The enclosing attempt cap never resets when the provider advances stages.
			cancel()
			return session.LaneIdentity{}, Result{Cause: context.DeadlineExceeded}, false
		case <-done:
			outcome := attempt.Outcome()
			if lane, admitted := attempt.Lane(); admitted && outcome.Admitted() {
				// Re-check path liveness when <-done wins a select race against
				// owner shutdown, retirement, or network replacement so executeStart's
				// defer detaches the lane without publishing Ready or direct_path_admitted.
				if interrupted, _, _, ok := p.activeInterruption(); ok {
					return session.LaneIdentity{}, interrupted, false
				}
				stopTimer()
				settle()
				return lane, Result{}, true
			}
			return session.LaneIdentity{}, resultFromAttemptOutcome(outcome, p.ctx.Err() != nil), false
		}
	}
}

func (p *Path) activeInterruption() (Result, string, Demand, bool) {
	p.mu.Lock()
	demand := p.demand
	retired := p.retired
	networkReplaced := p.replacedGeneration > p.activeGeneration
	contentStalled := p.lane.ID != 0 && p.contentRestartLane == p.lane
	p.mu.Unlock()
	if p.ctx.Err() != nil || demand == NoDemand {
		return Result{Stopped: true}, directReasonOwnerClosed, demand, true
	}
	// Check Native.Retired outside p.mu to match stopReason's lock ordering.
	if retired || p.nativeRetired() {
		return Result{Scope: protocolsession.PeerFailurePathTerminal, Cause: ErrPathTerminal}, directReasonPathRetired, demand, true
	}
	if networkReplaced {
		return Result{Cause: errNetworkGenerationReplaced}, directReasonNetworkChanged, demand, true
	}
	if contentStalled {
		return Result{Cause: errContentRouteExhausted}, directReasonContentStalled, demand, true
	}
	return Result{}, "", demand, false
}

func (p *Path) superviseAdmittedLane(
	binding v2signal.Binding,
	lane session.LaneIdentity,
	onAdmitted func(),
) (Result, string) {
	laneDone, early, reason, ok := p.beginLaneSupervision(binding, lane, onAdmitted)
	if !ok {
		return early, reason
	}
	var retention Timer
	var retainUntil <-chan time.Time
	defer func() {
		if retention != nil {
			retention.Stop()
		}
	}()
	if p.currentDemand() == BrowseDemand {
		retention = p.owner.config.Clock.NewTimer(PrewarmRetention)
		retainUntil = retention.C()
	}
	for {
		select {
		case <-p.ctx.Done():
			return Result{Stopped: true}, directReasonOwnerClosed
		case <-p.wake:
			if result, closeReason, done := p.handleSupervisionWake(&retention, &retainUntil); done {
				return result, closeReason
			}
		case <-retainUntil:
			if p.currentDemand() != ContentDemand {
				return Result{}, directReasonPrewarmExpired
			}
			retainUntil = nil
		case <-laneDone:
			return Result{Cause: errLaneLost}, directReasonLaneLost
		}
	}
}

func (p *Path) beginLaneSupervision(
	binding v2signal.Binding,
	lane session.LaneIdentity,
	onAdmitted func(),
) (<-chan struct{}, Result, string, bool) {
	if onAdmitted != nil {
		onAdmitted()
	}
	// Admitted negotiation attempts retire before Done(); lane liveness
	// comes exclusively from the session lane owner.
	if p.config.Content == nil {
		return nil, Result{Scope: protocolsession.PeerFailurePathTerminal, Cause: ErrConfig}, "", false
	}
	// The attempt has already installed the lane into the session; record
	// admission before checking liveness so early lane retirement still pairs
	// direct_path_admitted with direct_path_closed without publishing a dead lane.
	p.traceDirectPath(directEventAdmitted, binding, lane, "")
	laneDone, usable := p.config.Content.UsableLaneDone(lane)
	if !usable || signalled(laneDone) {
		return nil, Result{Cause: errLaneLost}, directReasonLaneLost, false
	}
	p.mu.Lock()
	p.lane = lane
	p.laneDone = laneDone
	p.mu.Unlock()
	if p.config.Native != nil {
		p.config.Native.SetAdmitted([16]byte(p.key.session), binding, true)
	}
	p.readyOnce.Do(func() { close(p.ready) })
	return laneDone, Result{}, "", true
}

func (p *Path) handleSupervisionWake(retention *Timer, retainUntil *<-chan time.Time) (Result, string, bool) {
	result, closeReason, demand, interrupted := p.activeInterruption()
	if interrupted {
		return result, closeReason, true
	}
	if demand == ContentDemand && *retention != nil {
		(*retention).Stop()
		*retainUntil = nil
	}
	return Result{}, "", false
}

func isSessionTerminalOutcome(outcome v2peer.ReceiverAttemptOutcome) bool {
	disposition := outcome.Disposition()
	return disposition == v2peer.ReceiverDispositionSessionUnsafe ||
		disposition == v2peer.ReceiverDispositionSessionUnavailable
}

func resultFromAttemptOutcome(outcome v2peer.ReceiverAttemptOutcome, ctxDone bool) Result {
	return Result{
		Scope:      outcome.RecoveryScope(),
		Cause:      outcome.RetainedCause(),
		Stopped:    outcome.LocallyCanceled() && ctxDone,
		outcome:    outcome,
		hasOutcome: true,
	}
}

func (p *Path) closeAttempt(attempt Attempt) {
	if attempt == nil {
		return
	}
	_ = attempt.Close()
	// Close joins settlement; if admission won the cancellation race before
	// closing, detach the transferred lane before discarding the attempt.
	if lane, admitted := attempt.Lane(); admitted && p.config.Content != nil {
		p.config.Content.DetachLane(lane)
	}
}
