package relayset

import "time"

// Stops carry no remaining lifetime. Suppress routine probes during an outage
// but let a long-running receiver rediscover a route without a new link.
const receiverStopProbeInterval = 10 * time.Minute

type receiverStopReport struct {
	cause    error
	sequence uint64
	probeAt  time.Time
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

func (recovery *ReceiverRecovery) startWave(config ReceiverConfig) ([]string, uint64, error) {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	candidates := config.Receiver.Capability.Relays
	eligible, err := recovery.endpointsLocked(candidates)
	if err != nil && config.ResolveEndpoints == nil && !config.incompleteCandidates {
		if skipped := recovery.recheckStopsLocked(candidates, recovery.stopSequence); len(skipped) != 0 {
			return skipped, recovery.stopSequence, nil
		}
	}
	return eligible, recovery.stopSequence, err
}

func (recovery *ReceiverRecovery) connectedLocked() {
	for _, route := range recovery.routes {
		route.stop = nil
	}
}

// Only a complete set of reports from this race can end a share. The cursor
// separates concurrent dials even when the clock has not advanced.
func (recovery *ReceiverRecovery) allRelaysStopped(candidates []string, cursor uint64) bool {
	recovery.mu.Lock()
	defer recovery.mu.Unlock()
	now := recovery.options.Clock.Now()
	for _, endpoint := range candidates {
		report := recovery.routeLocked(endpoint).stop
		if report == nil || report.sequence <= cursor || !now.Before(report.probeAt) {
			return false
		}
	}
	return len(candidates) != 0 && recovery.terminal == nil
}

// When the last alternative reports a stop, give only the skipped routes
// another dial. Current reports stay in place while those dials compete.
func (recovery *ReceiverRecovery) recheckStopsLocked(candidates []string, cursor uint64) []string {
	if cursor == 0 || recovery.terminal != nil {
		return nil
	}
	var skipped []string
	for _, endpoint := range candidates {
		route := recovery.routeLocked(endpoint)
		if route.stop == nil || route.disabled != nil {
			return nil
		}
		if route.stop.sequence <= cursor {
			skipped = append(skipped, endpoint)
		}
	}
	for _, endpoint := range skipped {
		recovery.routes[endpoint].stop = nil
	}
	return skipped
}
