package reachability

import "time"

type restartWindow struct {
	ServerRestart
	issued time.Time
}

// An address/MAP reset occurred after dispatch. An overlapping grant may
// have crossed a whole-second tick while the address recheck was in flight.
// The pre-reset reading and elapsed time both bound that possibility.
func (w restartWindow) supersedes(grant uint32, received time.Time) bool {
	if received.Before(w.issued) {
		// A reset inferred from a previous lease may predate other grants.
		return w.BeforeEpoch != 0 || grant > w.ObservedEpoch
	}
	if grant <= w.ObservedEpoch {
		return false
	}
	advance := time.Duration(grant-w.ObservedEpoch) * time.Second
	return (w.BeforeEpoch != 0 && grant >= w.BeforeEpoch) || advance > received.Sub(w.issued)+time.Second
}

// Caller holds a.mu. A late pre-reset reply must not revive an old
// grant. A reset remains actionable even when no grant can be published.
func (a *Authority) acceptGatewayEpoch(key resourceKey, r *resource, result gatewayResult, now time.Time) bool {
	restart, observed := r.restarts[result.Lease.GatewayID]
	r.restarts = nil
	if result.Status == LeaseGranted && observed && restart.supersedes(result.Lease.GrantEpoch, now) {
		if r.term != nil {
			r.term.renewal.at = now
		}
		return false
	}
	if result.Restart != nil {
		window := restartWindow{ServerRestart: *result.Restart, issued: result.issued}
		a.invalidateRestartedLeases(key, r, window, now)
	}
	return true
}

// Caller holds a.mu so sibling replies cannot publish an obsolete server epoch.
func (a *Authority) invalidateRestartedLeases(key resourceKey, r *resource, restart restartWindow, now time.Time) {
	for otherKey, other := range a.resources {
		if other == r || otherKey.endpoint.Egress != key.endpoint.Egress {
			continue
		}
		if other.cancel != nil {
			if other.restarts == nil {
				other.restarts = make(map[string]restartWindow)
			}
			other.restarts[restart.GatewayID] = restart
		}
		if term := other.term; term != nil && term.lease.GatewayID == restart.GatewayID && restart.supersedes(term.lease.GrantEpoch, term.confirmedAt) {
			term.invalidate(now)
		}
	}
}
