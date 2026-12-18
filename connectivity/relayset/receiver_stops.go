package relayset

import (
	"time"

	"github.com/windshare/windshare/core/diagnostics"
)

// Stops carry no remaining lifetime. Suppress routine probes during an outage
// but let a long-running receiver rediscover a route without a new link.
const receiverStopProbeInterval = 10 * time.Minute

type receiverStopReport struct {
	cause   error
	waveID  uint64
	probeAt time.Time
}

func (route *endpointRecovery) rejection(now time.Time) error {
	if route.disabled != nil {
		return route.disabled
	}
	if route.stop != nil {
		if now.Before(route.stop.probeAt) {
			return route.stop.cause
		}
		route.stop = nil
	}
	return nil
}

func (recovery *ReceiverRecovery) startWave(snapshot receiverCandidates) ([]string, uint64, error) {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	recovery.nextWaveID++
	waveID := recovery.nextWaveID
	candidates := snapshot.endpoints
	eligible, err := recovery.endpointsLocked(candidates)
	if err != nil && snapshot.pending == nil {
		if skipped := recovery.recheckStopsLocked(candidates, waveID); len(skipped) != 0 {
			return skipped, waveID, nil
		}
	}
	return eligible, waveID, err
}

func (recovery *ReceiverRecovery) clearStopReportsLocked() {
	for _, route := range recovery.routes {
		route.stop = nil
	}
}

// An older session can report a stop while the current race is still dialing.
// Only the current wave's own replies can end a share.
func (recovery *ReceiverRecovery) allRelaysStopped(candidates []string, waveID uint64) bool {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	now := recovery.options.Clock.Now()
	for _, endpoint := range candidates {
		route := recovery.routeLocked(endpoint)
		report := route.stop
		if route.disabled != nil || report == nil || report.waveID != waveID || !now.Before(report.probeAt) {
			return false
		}
	}
	return waveID != 0 && len(candidates) != 0 && recovery.terminal == nil
}

// When the last alternative refuses admission, a cached stop may hide the
// only usable route. A denial still cannot count toward allRelaysStopped.
func (recovery *ReceiverRecovery) recheckStopsLocked(candidates []string, waveID uint64) []string {
	if recovery.terminal != nil {
		return nil
	}
	var skipped []string
	for _, endpoint := range candidates {
		route := recovery.routeLocked(endpoint)
		if route.disabled != nil {
			continue
		}
		if route.stop == nil {
			return nil
		}
		if route.stop.waveID < waveID {
			skipped = append(skipped, endpoint)
		}
	}
	for _, endpoint := range skipped {
		recovery.routes[endpoint].stop = nil
		recovery.routes[endpoint].recheckedIn = waveID
	}
	return skipped
}

// Capture one decision per wave. A connected generation invalidates earlier
// receipts, so neither a stale report nor a late lane failure proves a stop.
func (receiver *Receiver) traceSelection(confirmed bool) {
	recovery := receiver.config.recovery
	sink := recovery.options.Diagnostics
	if !sink.Enabled() {
		return
	}
	candidates := receiver.candidateSnapshot()
	var current, cached, cooling, rechecked, disabled uint64
	recovery.mu.Lock()
	now := recovery.options.Clock.Now()
	for _, endpoint := range candidates.endpoints {
		route := recovery.routes[endpoint]
		if route == nil {
			continue
		}
		if route.recheckedIn == receiver.waveID {
			rechecked++
		}
		switch {
		case route.disabled != nil:
			disabled++
		case route.stop != nil && route.stop.waveID == receiver.waveID:
			current++
		case route.stop != nil:
			cached++
		case route.backoff.until.After(now):
			cooling++
		}
	}
	recovery.mu.Unlock()
	sink.Emit(diagnostics.New("receive.relay_selection", diagnostics.Fields{
		"share_id": diagnostics.Text(receiver.config.Receiver.Capability.ShareID),
		"round":    diagnostics.Uint(receiver.waveID), "candidates": diagnostics.Uint(uint64(len(candidates.endpoints))),
		"complete": diagnostics.Bool(candidates.pending == nil), "connected": diagnostics.Bool(receiver.current() != nil),
		"stopped": diagnostics.Uint(current), "cached_stops": diagnostics.Uint(cached),
		"rechecked": diagnostics.Uint(rechecked), "cooling": diagnostics.Uint(cooling), "disabled": diagnostics.Uint(disabled),
		"confirmed_stop": diagnostics.Bool(confirmed),
	}))
}
