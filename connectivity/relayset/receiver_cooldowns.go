package relayset

import "time"

// ReceiverCooldowns is an immutable snapshot for the next interactive attempt
// of the same receive operation. An explicit retry can recheck a denial or an
// old stop, but cannot shorten or renew an endpoint's admission deadline.
type ReceiverCooldowns struct {
	routes   map[string]endpointBackoff
	earliest time.Time
	clock    Clock
}

// RetryAfter is zero whenever a manual retry could still find another route.
func (c ReceiverCooldowns) RetryAfter() time.Duration {
	if c.earliest.IsZero() {
		return 0
	}
	return max(0, c.earliest.Sub(c.clock.Now()))
}

func (c ReceiverCooldowns) initialRoutes(clock Clock) map[string]*endpointRecovery {
	routes := make(map[string]*endpointRecovery)
	if len(c.routes) == 0 {
		return routes
	}
	now := clock.Now()
	for endpoint, backoff := range c.routes {
		if backoff.until.After(now) {
			routes[endpoint] = &endpointRecovery{backoff: backoff}
		}
	}
	return routes
}

// Cooldowns is called after the attempt's lanes and replacement joins have
// settled. An attempt can end without a session, even while waiting for a
// deadline inherited from a previous attempt.
func (recovery *ReceiverRecovery) Cooldowns(config ReceiverConfig) ReceiverCooldowns {
	snapshot := ReceiverCooldowns{clock: recovery.options.Clock}
	now := snapshot.clock.Now()
	recovery.mu.Lock()
	for endpoint, route := range recovery.routes {
		if route.backoff.until.After(now) {
			if snapshot.routes == nil {
				snapshot.routes = make(map[string]endpointBackoff)
			}
			snapshot.routes[endpoint] = route.backoff
		}
	}
	recovery.mu.Unlock()
	if len(snapshot.routes) == 0 {
		return snapshot
	}

	// Discovery may have resolved another alias since the last wave. A
	// partial view cannot justify telling the user that every relay is busy.
	config.Clock = snapshot.clock
	candidates, err := config.candidates()
	if err != nil || candidates.pending != nil {
		return snapshot
	}
	var earliest time.Time
	for _, endpoint := range candidates.endpoints {
		backoff, ok := snapshot.routes[endpoint]
		if !ok {
			return snapshot
		}
		if earliest.IsZero() || backoff.until.Before(earliest) {
			earliest = backoff.until
		}
	}
	snapshot.earliest = earliest
	return snapshot
}
