package peerset

import (
	"time"

	diag "github.com/windshare/windshare/core/diagnostics"
)

func (p *Path) freshWave() recoveryWave {
	p.mu.Lock()
	p.hints.clear()
	generation := p.replacedGeneration
	p.mu.Unlock()
	return recoveryWave{started: p.owner.config.Clock.Now(), generation: generation}
}

// The receiver budget spans networks. Only the path's wave (including its
// mapping window) belongs to a particular local network generation.
func (p *Path) rearmLocalWave(wave *recoveryWave, started time.Time, progress attemptProgress) {
	if p.config.StopAfterWave {
		return
	}
	p.mu.Lock()
	generation := p.replacedGeneration
	if generation <= wave.generation || p.demand != ContentDemand || p.retired {
		p.mu.Unlock()
		return
	}
	// A change during Prepare or Start can already be covered by this
	// attempt. An unsettled notice belongs to the next reservation instead.
	if progress == attemptStarted && p.hints.localNetwork {
		p.mu.Unlock()
		return
	}
	if progress == attemptUnstarted {
		// Coalesced notices from the old wave must not spend the new
		// router's late mapping reservation on its first attempt.
		p.hints.clear()
	}
	p.mu.Unlock()

	*wave = recoveryWave{started: started, generation: generation}
	if progress == attemptStarted {
		wave.attempts, wave.opportunities = 1, 1
		// The old wave may already have spent its late reservation.
		p.reserveMappingOpportunity(p.owner.config.Clock.Now())
	}
	if p.config.Trace.Enabled() {
		p.config.Trace.Emit(diag.New("direct_wave_restarted", diag.Fields{
			"reason":                diag.Text(directReasonNetworkChanged),
			"network_generation_id": diag.Uint(generation),
			"attempts":              diag.Number(float64(wave.attempts)),
		}).Correlate(diag.Fields{
			"protocol_session_id": diag.Identity(p.key.session[:]),
			"peer_path_id":        diag.Identity(p.key.path[:]),
		}))
	}
}
