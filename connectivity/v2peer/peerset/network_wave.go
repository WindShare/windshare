package peerset

import (
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/v2signal"
)

func (p *Path) freshWave() recoveryWave {
	p.mu.Lock()
	p.hints.clear()
	watermark := p.replacedGeneration
	p.mu.Unlock()
	return recoveryWave{started: p.owner.config.Clock.Now(), replacedWatermark: watermark}
}

func (p *Path) allowsLocalWaveRestart() bool {
	return p.config.Purpose != v2signal.ThroughputExploration
}

func (p *Path) pendingLocalWaveGenerationLocked(wave recoveryWave) (uint64, bool) {
	generation := p.replacedGeneration
	if generation > wave.replacedWatermark && p.demand == ContentDemand && !p.retired && !p.closing {
		return generation, true
	}
	return 0, false
}

// The receiver budget spans networks; only a path's recovery wave (including
// its ICE profile footprint and late-mapping window) belongs to one local
// network generation.
func (p *Path) pendingLocalWaveGeneration(wave recoveryWave) (uint64, bool) {
	if !p.allowsLocalWaveRestart() || p.ctx.Err() != nil {
		return 0, false
	}
	p.mu.Lock()
	generation, ok := p.pendingLocalWaveGenerationLocked(wave)
	p.mu.Unlock()
	return generation, ok
}

func (p *Path) hasPendingLocalWave(wave recoveryWave) bool {
	_, ok := p.pendingLocalWaveGeneration(wave)
	return ok
}

// rotateLocalWave starts a fresh wave before wave-exhaustion or reservation
// checks when a local network switch supersedes the current wave. Rotating
// atomically clears prior-wave hints just like freshWave/nextWave while
// leaving p.replacedGeneration intact for stale-attempt interruption, since
// Attempt 1 of the new wave launches immediately without waiting.
func (p *Path) rotateLocalWave(wave *recoveryWave) {
	if !p.allowsLocalWaveRestart() || p.ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	generation, ok := p.pendingLocalWaveGenerationLocked(*wave)
	if ok {
		p.hints.clear()
	}
	p.mu.Unlock()
	if !ok {
		return
	}
	hadWave := wave.opportunities > 0 || wave.replacedWatermark > 0
	*wave = recoveryWave{started: p.owner.config.Clock.Now(), replacedWatermark: generation}
	if hadWave {
		p.traceDirectWaveRestarted(generation)
	}
}

// adoptReplacementWave binds an attempt that already executed on a replacement
// generation (e.g., switch during Prepare or Start beating LocalNetworkChanged)
// to that generation's wave. When an earlier opportunity had already run on the
// prior network, it promotes the attempt to Attempt 1 of a fresh wave, resets
// native ICE profile rotation, and restores a deferred mapping reservation.
func (p *Path) adoptReplacementWave(wave *recoveryWave, started time.Time, attemptGen uint64) bool {
	generation, ok := p.pendingLocalWaveGeneration(*wave)
	if !ok || attemptGen < generation {
		return false
	}
	now := p.owner.config.Clock.Now()
	if wave.opportunities <= 1 {
		// The wave's very first opportunity already launched on the replacement
		// generation after BeginWave; keep its profile progression intact and
		// avoid reporting a restart when no prior-generation wave had begun.
		priorWatermark := wave.replacedWatermark
		wave.started = started
		wave.replacedWatermark = generation
		wave.startedAttempts = 1
		p.reserveMappingOpportunity(now)
		if priorWatermark > 0 {
			p.traceDirectWaveRestarted(generation)
		}
		return true
	}
	*wave = recoveryWave{
		started:           started,
		replacedWatermark: generation,
		attempts:          1,
		opportunities:     1,
		startedAttempts:   1,
	}
	p.reserveMappingOpportunity(now)
	if p.config.Native != nil {
		p.config.Native.BeginWave([16]byte(p.key.session), p.key.path)
	}
	p.traceDirectWaveRestarted(generation)
	return true
}

// rollbackStaleWaveSlot restores a wave slot spent by a stale-generation lease
// after the wave already rotated to a newer network generation, while keeping
// the shared receive budget charged.
func (p *Path) rollbackStaleWaveSlot(wave *recoveryWave, attemptGen uint64) {
	if attemptGen >= wave.replacedWatermark {
		return
	}
	wave.attempts = max(wave.attempts-1, 0)
	wave.opportunities = max(wave.opportunities-1, 0)
}

// settlePendingLocalWave handles post-attempt settlement when a local network
// switch has superseded the current wave, avoiding zero-hold PeerPathDemand
// withdrawals across immediate rotations and adopting attempts that already
// ran on the replacement generation.
func (p *Path) settlePendingLocalWave(
	wave *recoveryWave,
	attempt attemptExecution,
	deferred bool,
) (stop *Result, handled bool) {
	pendingGen, ok := p.pendingLocalWaveGeneration(*wave)
	if !ok {
		return nil, false
	}
	if attempt.progress == attemptStarted &&
		attempt.generation >= pendingGen &&
		!errors.Is(attempt.result.Cause, ErrWaveExhausted) &&
		!deferred &&
		p.adoptReplacementWave(wave, attempt.started, attempt.generation) {
		p.setResourceActive(p.deferred != nil)
		return p.waitRetry(wave.attempts), true
	}
	if deferred {
		wave.attempts--
		p.setResourceActive(true)
		return p.waitBudgetRetry(), true
	}
	p.setResourceActive(true)
	return nil, true
}

func (p *Path) afterAdmittedAttempt(wave *recoveryWave, attempt attemptExecution) *Result {
	if p.hasPendingLocalWave(*wave) && errors.Is(attempt.result.Cause, errNetworkGenerationReplaced) {
		// Keep mapping demand active across a local network switch so Path.run
		// rotates cleanly without a zero-hold PeerPathDemand withdrawal.
		p.setResourceActive(true)
		return nil
	}
	p.setResourceActive(false)
	*wave = p.freshWave()
	return nil
}
