package relayset

import "time"

// Stops carry no remaining lifetime. Suppress routine probes during an outage
// but let a long-running receiver rediscover a route without a new link.
const receiverStopProbeInterval = 10 * time.Minute

type receiverStopReport struct {
	cause   error
	waveID  uint64
	probeAt time.Time
}

func (recovery *ReceiverRecovery) rejectionLocked(endpoint string, now time.Time) error {
	route := recovery.routeLocked(endpoint)
	if route.disabled != nil {
		return route.disabled
	}
	if route.stop != nil {
		if now.Before(route.stop.probeAt) {
			return route.stop.cause
		}
		recovery.releaseStopLocked(endpoint, "stop_probe_due")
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

// Publish the invalidation before WaitReady can expose the session. Losing
// dials may still finish after the application has started using the winner.
func (recovery *ReceiverRecovery) connectedLocked(waveID uint64) {
	if waveID < recovery.nextWaveID {
		return
	}
	recovery.connectedWave = waveID
	recovery.clearStopReportsLocked("stop_cleared_on_connect")
}

func (recovery *ReceiverRecovery) cacheStopLocked(endpoint string, cause error, waveID uint64) {
	route := recovery.routes[endpoint]
	// A superseded initial dial cannot park the route for the next session.
	// A retired lane (round zero) can guide routing, but must never demote a
	// fresh reply to a skipped candidate and trigger a second probe.
	if waveID != 0 && (waveID <= recovery.connectedWave || waveID < recovery.nextWaveID) {
		recovery.traceStopLocked(endpoint, "stop_ignored_stale", waveID)
		return
	}
	if route.stop != nil && route.stop.waveID > waveID {
		recovery.traceStopLocked(endpoint, "stop_preserved_fresh_reply", route.stop.waveID)
		return
	}
	route.stop = &receiverStopReport{
		cause: cause, waveID: waveID,
		probeAt: recovery.options.Clock.Now().Add(receiverStopProbeInterval),
	}
	recovery.traceStopLocked(endpoint, stopCached, waveID)
}

func (recovery *ReceiverRecovery) clearStopReportsLocked(reason string) {
	for endpoint := range recovery.routes {
		recovery.releaseStopLocked(endpoint, reason)
	}
}

func (recovery *ReceiverRecovery) releaseStopLocked(endpoint, reason string) {
	route := recovery.routes[endpoint]
	if route.stop != nil {
		recovery.traceStopLocked(endpoint, reason, route.stop.waveID)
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
		recovery.releaseStopLocked(endpoint, "stop_recheck")
		recovery.routes[endpoint].recheckedIn = waveID
	}
	return skipped
}
