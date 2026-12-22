package peerset

import (
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type waveOutcomeKind uint8

const (
	waveStopped waveOutcomeKind = iota
	waveNetworkChanged
	waveAdmittedEnded
	waveBrowseDormant
	waveExhausted
)

type waveOutcome struct {
	kind        waveOutcomeKind
	result      Result
	emitRestart bool
}

// peerWave owns one bounded direct recovery wave: its wall-clock start, local
// network generation baseline, attempt counts, and optional deferred
// late-mapping reservation. Leaving a wave releases its deferred reservation
// cleanly so subsequent waves always start from fresh state.
type peerWave struct {
	path          *Path
	started       time.Time
	generation    uint64
	attempts      int
	opportunities int
	hasStarted    bool
	deferred      *reservedAttempt
}

func (p *Path) newWave(generation uint64, emitRestart bool) *peerWave {
	if emitRestart && generation > 0 {
		p.traceDirectWaveRestarted(generation)
	}
	return &peerWave{
		path:       p,
		started:    p.owner.config.Clock.Now(),
		generation: generation,
	}
}

func (p *Path) beginWave(emitRestart bool) *peerWave {
	p.mu.Lock()
	p.hints.clear()
	generation := p.replacedGeneration
	p.mu.Unlock()
	return p.newWave(generation, emitRestart)
}

func (p *Path) allowsLocalWaveRestart() bool {
	return p.config.Purpose != v2signal.ThroughputExploration
}

func (p *Path) hasPendingLocalWaveLocked(waveGeneration uint64) bool {
	return p.allowsLocalWaveRestart() && p.ctx.Err() == nil &&
		p.replacedGeneration > waveGeneration && p.demand == ContentDemand && !p.retired && !p.closing
}

func (p *Path) hasPendingLocalWave(waveGeneration uint64) bool {
	if !p.allowsLocalWaveRestart() || p.ctx.Err() != nil {
		return false
	}
	p.mu.Lock()
	ok := p.hasPendingLocalWaveLocked(waveGeneration)
	p.mu.Unlock()
	return ok
}

func (p *Path) runWave(w *peerWave) waveOutcome {
	defer w.releaseDeferred()
	for {
		if stop := p.stopReason(); stop != nil {
			return waveOutcome{kind: waveStopped, result: *stop}
		}
		if w.superseded() {
			return waveOutcome{kind: waveNetworkChanged, emitRestart: w.hasActivity()}
		}
		if w.exhausted(p.owner.config.Clock.Now(), p.minimumOpportunity()) {
			return waveOutcome{kind: waveExhausted}
		}
		opportunity, outcome := w.prepareOpportunity()
		if outcome != nil {
			return *outcome
		}
		if opportunity == nil {
			continue
		}
		w.attempts++
		w.opportunities++
		p.setResourceActive(true)
		attempt := p.executePrepared(opportunity, w.releaseDeferred)
		if outcome := w.afterAttempt(attempt); outcome != nil {
			return *outcome
		}
	}
}

func (p *Path) waitNextWave(w *peerWave) (*peerWave, *Result) {
	prevGeneration := w.generation
	w.releaseDeferred()
	p.setResourceActive(false)
	nativeRetired := p.ctx.Err() == nil && p.nativeRetired()
	p.mu.Lock()
	if stop := p.finishStopLocked(nativeRetired); stop != nil {
		p.mu.Unlock()
		return nil, stop
	}
	// Re-check local network replacement under the terminal commit lock so a
	// switch arriving during setResourceActive/nativeRetired starts the new
	// network's wave instead of terminating WaveSinglePerNetwork prematurely.
	if p.hasPendingLocalWaveLocked(prevGeneration) {
		p.hints.clear()
		generation := p.replacedGeneration
		p.mu.Unlock()
		return p.newWave(generation, true), nil
	}
	if p.stopsAfterWave() || p.demand == BrowseDemand {
		result := Result{Cause: ErrWaveExhausted}
		p.finishLocked(result)
		p.mu.Unlock()
		return nil, &result
	}
	p.mu.Unlock()
	if !p.wait(max(RefillWindow-p.owner.config.Clock.Now().Sub(w.started), 0), waitForNextWave) {
		return nil, &Result{Stopped: true}
	}
	if stop := p.stopReason(); stop != nil {
		return nil, stop
	}
	// Discard stale connectivity hints from the spent wave so the fresh wave
	// keeps its deferred late-mapping opportunity intact.
	next := p.beginWave(false)
	if next.generation > prevGeneration {
		p.traceDirectWaveRestarted(next.generation)
	}
	return next, nil
}

func (w *peerWave) remaining(now time.Time) time.Duration {
	return WaveBudget - now.Sub(w.started)
}

func (w *peerWave) exhausted(now time.Time, minimum time.Duration) bool {
	return w.attempts >= AttemptsPerWave || ((w.opportunities > 0 || w.attempts > 0) && w.remaining(now) < minimum)
}

func (w *peerWave) hasActivity() bool {
	return w.hasStarted || w.generation > 0
}

func (w *peerWave) superseded() bool {
	return w.path.hasPendingLocalWave(w.generation)
}

func (w *peerWave) releaseDeferred() {
	if w == nil || w.deferred == nil {
		return
	}
	w.deferred.settle(false, 0)
	w.deferred = nil
}

func (w *peerWave) reserveMappingOpportunity(now time.Time) {
	p := w.path
	if p.config.Purpose != v2signal.ThroughputExploration && w.deferred == nil && p.config.Native != nil && p.currentDemand() == ContentDemand {
		w.deferred = p.budget().reserveDeferred(now, p.attemptBudget())
	}
}

func (w *peerWave) awaitMappingOpportunity() bool {
	p := w.path
	if w.deferred == nil || w.attempts != AttemptsPerWave-1 || p.hasConnectivityHint() {
		return true
	}
	now := p.owner.config.Clock.Now()
	delay := max(min(MappingOpportunityDelay, WaveBudget-p.minimumOpportunity())-now.Sub(w.started), 0)
	p.setResourceActive(true)
	return p.wait(delay, waitForConnectivity)
}

func (w *peerWave) reserveAttemptBudget(now time.Time, limit time.Duration) (func(time.Duration), time.Duration) {
	p := w.path
	// Keep the wave's deferred mapping reservation intact until at least one
	// attempt in this wave has launched (or until the final attempt), preventing
	// an early or coalesced mapping hint from stealing the router's late window.
	if w.deferred != nil && ((w.hasStarted && p.hasMappingHint()) || w.attempts == AttemptsPerWave-1) {
		return w.takeDeferred(), 0
	}
	refund, delay := p.budget().reserve(now, limit)
	if refund == nil && w.deferred != nil {
		return w.takeDeferred(), 0
	}
	return refund, delay
}

func (w *peerWave) takeDeferred() func(time.Duration) {
	reserved := w.deferred
	w.deferred = nil
	return func(used time.Duration) { reserved.settle(true, used) }
}

func (w *peerWave) prepareOpportunity() (*attemptOpportunity, *waveOutcome) {
	p := w.path
	if !w.awaitMappingOpportunity() {
		return nil, &waveOutcome{kind: waveStopped, result: Result{Stopped: true}}
	}
	if stop := p.stopReason(); stop != nil {
		return nil, &waveOutcome{kind: waveStopped, result: *stop}
	}
	if w.superseded() {
		return nil, &waveOutcome{kind: waveNetworkChanged, emitRestart: w.hasActivity()}
	}
	now := p.owner.config.Clock.Now()
	if w.attempts == 0 {
		w.reserveMappingOpportunity(now)
	}
	if w.opportunities == 0 {
		w.started = now
	} else if w.exhausted(now, p.minimumOpportunity()) {
		return nil, &waveOutcome{kind: waveExhausted}
	}
	limit := min(p.attemptBudget(), w.remaining(now))
	refund, delay := w.reserveAttemptBudget(now, limit)
	if refund == nil {
		if p.stopsAfterWave() {
			return nil, &waveOutcome{kind: waveStopped, result: Result{Cause: ErrWaveExhausted}}
		}
		// Local-network rotations keep mapping demand active assuming the fresh
		// wave launches immediately; once it instead sleeps on an exhausted
		// shared budget (where w.deferred is guaranteed nil), drop demand so
		// the peer stops renewing router port mappings during waitForBudget.
		p.setResourceActive(false)
		if !p.wait(delay, waitForBudget) {
			return nil, &waveOutcome{kind: waveStopped, result: Result{Stopped: true}}
		}
		return nil, nil
	}
	if w.opportunities == 0 && p.config.Native != nil {
		p.config.Native.BeginWave([16]byte(p.key.session), p.key.path)
	}
	binding, err := p.freshBinding()
	if err != nil {
		refund(0)
		p.budget().refundUnstartedAttempt()
		return nil, &waveOutcome{kind: waveStopped, result: Result{Scope: protocolsession.PeerFailurePathTerminal, Cause: err}}
	}
	prePrepareHints := p.snapshotHints()
	opportunity, err := p.prepareProvider(w, binding, limit, refund)
	if err == nil {
		return opportunity, nil
	}
	refund(0)
	w.attempts++
	w.opportunities++
	return nil, w.afterAttempt(attemptExecution{
		result:     Result{Cause: err, Stopped: p.ctx.Err() != nil},
		progress:   attemptUnstarted,
		generation: w.generation,
		preHints:   prePrepareHints,
	})
}

func (w *peerWave) afterAttempt(attempt attemptExecution) *waveOutcome {
	p := w.path
	result, progress := attempt.result, attempt.progress
	deferred := isAttemptDeferred(result, progress)
	if progress == attemptUnstarted || (deferred && progress != attemptAdmitted) {
		p.budget().refundUnstartedAttempt()
	}
	if p.config.Purpose == v2signal.ThroughputExploration {
		return &waveOutcome{kind: waveStopped, result: result}
	}
	if p.shouldAwaitBrowseContent(result) {
		p.setResourceActive(false)
		return &waveOutcome{kind: waveBrowseDormant}
	}
	if result.Stopped || result.Scope == protocolsession.PeerFailureSessionTerminal || result.Scope == protocolsession.PeerFailurePathTerminal {
		return &waveOutcome{kind: waveStopped, result: result}
	}
	if progress == attemptAdmitted {
		if w.superseded() && errors.Is(result.Cause, errNetworkGenerationReplaced) {
			// Keep mapping demand active while resetting native direct=false so
			// the next wave starts immediately without a zero-hold withdrawal.
			p.setResourceActive(true)
			return &waveOutcome{kind: waveNetworkChanged, emitRestart: true}
		}
		p.setResourceActive(false)
		return &waveOutcome{kind: waveAdmittedEnded}
	}
	if progress == attemptStarted {
		w.hasStarted = true
		// Bind a brand-new wave to its first launched attempt's factual
		// generation when no prior-generation attempt ever ran on this wave,
		// preventing a Prepare-phase switch on Attempt 1 from emitting a bogus
		// restart trace or resetting STUN profile rotation. Align Path's
		// observed generation as well so a delayed same-generation notice
		// cannot bypass Attempt 1's backoff or hide a subsequent switch.
		if w.opportunities == 1 && w.generation == 0 && attempt.generation > 0 && !deferred {
			w.generation = attempt.generation
			p.advanceNetworkGeneration(attempt.generation)
		}
	}
	if w.superseded() {
		if deferred && !p.wait(ResourceRetryDelay, waitForBudget) {
			return &waveOutcome{kind: waveStopped, result: Result{Stopped: true}}
		}
		return &waveOutcome{kind: waveNetworkChanged, emitRestart: w.hasActivity()}
	}
	if errors.Is(result.Cause, ErrWaveExhausted) {
		p.setResourceActive(false)
		return &waveOutcome{kind: waveExhausted}
	}
	// Capacity deferral proves the remote did not start ICE. Preserve the finite
	// wall-clock wave and application rate limits, but return its negotiation allowance.
	if deferred {
		w.attempts--
		p.setResourceActive(w.deferred != nil)
		if !p.wait(ResourceRetryDelay, waitForBudget) {
			return &waveOutcome{kind: waveStopped, result: Result{Stopped: true}}
		}
		return nil
	}
	p.settleFailedAttemptHints(attempt.preHints, attempt.generation)
	p.setResourceActive(w.deferred != nil)
	if !p.wait(time.Duration(w.attempts)*time.Second, waitForConnectivity) {
		return &waveOutcome{kind: waveStopped, result: Result{Stopped: true}}
	}
	return nil
}
