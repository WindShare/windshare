package peerset

import (
	"errors"
	"time"

	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"
)

func (p *Path) freshWave() recoveryWave {
	p.mu.Lock()
	p.hints.clear()
	generation := p.replacedGeneration
	p.mu.Unlock()
	return recoveryWave{started: p.owner.config.Clock.Now(), generation: generation}
}

// The receiver budget spans networks; only a path's recovery wave (including
// its ICE profile footprint and late-mapping window) belongs to one local
// network generation.
func (p *Path) pendingLocalWaveGeneration(wave recoveryWave) (uint64, bool) {
	if p.config.StopAfterWave || p.ctx.Err() != nil {
		return 0, false
	}
	p.mu.Lock()
	generation := p.replacedGeneration
	ok := generation > wave.generation && p.demand == ContentDemand && !p.retired && !p.closing
	p.mu.Unlock()
	if !ok {
		return 0, false
	}
	return generation, true
}

func (p *Path) hasPendingLocalWave(wave recoveryWave) bool {
	_, ok := p.pendingLocalWaveGeneration(wave)
	return ok
}

// rotateLocalWave starts a fresh wave before wave-exhaustion or reservation
// checks when a local network switch supersedes the current wave. Pending
// connectivity hints remain untouched so executeStart stays the sole
// settlement point once a current-generation attempt actually launches.
func (p *Path) rotateLocalWave(wave *recoveryWave) {
	generation, ok := p.pendingLocalWaveGeneration(*wave)
	if !ok {
		return
	}
	*wave = recoveryWave{started: p.owner.config.Clock.Now(), generation: generation}
	p.traceDirectWaveRestarted(generation, 0)
}

// adoptReplacementWave promotes an attempt that already executed on a
// replacement generation (e.g., switch during Prepare or Start beating
// LocalNetworkChanged) to Attempt 1 of that generation's wave, resetting
// native ICE profile selection and restoring a deferred mapping reservation.
func (p *Path) adoptReplacementWave(wave *recoveryWave, started time.Time, attemptGen uint64) {
	generation, ok := p.pendingLocalWaveGeneration(*wave)
	if !ok || attemptGen < generation {
		return
	}
	*wave = recoveryWave{started: started, generation: generation, attempts: 1, opportunities: 1}
	p.reserveMappingOpportunity(p.owner.config.Clock.Now())
	if p.config.Native != nil {
		p.config.Native.BeginWave([16]byte(p.key.session), p.key.path)
	}
	p.traceDirectWaveRestarted(generation, wave.attempts)
}

// keepResourceForLocalWave keeps native mapping demand active across an
// immediate local-network wave rotation or stale-lease retry so we never emit a
// spurious zero-hold PeerPathDemand withdrawal right before relaunching.
func (p *Path) keepResourceForLocalWave(wave recoveryWave, attempt attemptExecution) bool {
	result := attempt.result
	if p.config.Purpose == v2signal.ThroughputExploration ||
		attempt.progress == attemptAdmitted ||
		result.Stopped ||
		result.Scope == protocolsession.PeerFailureSessionTerminal ||
		result.Scope == protocolsession.PeerFailurePathTerminal ||
		errors.Is(result.Cause, ErrWaveExhausted) {
		return false
	}
	if p.hasPendingLocalWave(wave) {
		return true
	}
	return !p.config.StopAfterWave &&
		errors.Is(result.Cause, errNetworkGenerationReplaced) &&
		attempt.generation < wave.generation
}

// rollbackStaleWaveSlot restores a wave slot spent by a stale-generation lease
// after the wave already rotated to a newer network generation, while keeping
// the shared receive budget charged.
func (p *Path) rollbackStaleWaveSlot(wave *recoveryWave, attemptGen uint64) {
	if attemptGen >= wave.generation {
		return
	}
	wave.attempts = max(wave.attempts-1, 0)
	wave.opportunities = max(wave.opportunities-1, 0)
}
