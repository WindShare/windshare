package reachability

import "time"

// The last attempt still fits inside the second half of a default lease,
// leaving room for gateway latency. Shorter terms can exhaust time first.
const (
	initialRenewalBackoff = 2 * time.Second
	maxRenewalBackoff     = 20 * time.Second
	maxUnconfirmedRetries = 5
)

type leaseTerm struct {
	expires  time.Time
	renewAt  time.Time
	backoffs int
	// A confirmed renewal or proven loss supersedes this write. Until then
	// its possible lifetime is independent of the published deadline.
	pending *renewalHold
}

// Pin the addresses selected for the write. A later discovery refresh can
// change which aliases the router advertises before the lease expires.
type renewalHold struct {
	routers RouterGroup
	hold    creationHold
}

func confirmedTerm(issued time.Time, lifetime time.Duration) leaseTerm {
	// Response latency must never extend the permission granted by the gateway.
	return leaseTerm{expires: issued.Add(lifetime), renewAt: issued.Add(lifetime / 2)}
}

func (t leaseTerm) unconfirmedExpired(now time.Time) bool {
	return t.pending != nil && !now.Before(t.expires)
}

func (t *leaseTerm) backoff(now time.Time) time.Duration {
	t.backoffs++
	if t.backoffs <= maxUnconfirmedRetries {
		delay := min(initialRenewalBackoff<<(t.backoffs-1), maxRenewalBackoff)
		if next := now.Add(delay); next.Before(t.expires) {
			t.renewAt = next
			return delay
		}
	}
	// Exhaustion stops writes but leaves the original lease usable until expiry.
	t.renewAt = t.expires
	return 0
}

func (a *Authority) expireRenewal(key resourceKey, r *resource, now time.Time) Event {
	return r.endFailedTerm(r.term.pending.routers, Event{
		Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: r.lease.GatewayID,
		CreationHold: a.preserveRenewal(key, r, now),
	})
}

// Caller holds a.mu. A delayed maintenance pass cannot restart the hold.
func (a *Authority) preserveRenewal(key resourceKey, r *resource, now time.Time) time.Duration {
	hold := r.term.pending.hold
	if a.closed || key.endpoint.Generation <= a.retiredThrough || (!hold.expires.IsZero() && !hold.expires.After(now)) {
		return 0
	}
	a.holds.put(holdKey{resourceKey: key}, r.term.pending.routers, hold)
	return max(0, hold.expires.Sub(now))
}

// Retiring the handle is the single charge point, whether a renewal
// proved loss immediately or remained unresolved through expiry.
func (r *resource) endFailedTerm(group RouterGroup, event Event) Event {
	budget := r.groupRecovery(group)
	budget.failedTerms++
	if budget.exhausted() {
		event.Kind = recoveryExhaustedEvent
	}
	r.gateway = nil
	r.lease = Lease{}
	r.term = leaseTerm{}
	r.creation.reset()
	r.refreshPending = false
	return event
}

// A transient failure cannot erase evidence of an ambiguous reply.
// Retries against a live handle never spend reinstallation attempts.
func (a *Authority) failRenewal(key resourceKey, r *resource, result gatewayResult, now time.Time) Event {
	event := Event{Kind: "lease-failed", Endpoint: key.endpoint, Scope: key.scope, GatewayID: r.lease.GatewayID, Error: result.Err}
	if result.Status == LeaseLost {
		a.retainConstraints(key, result, now, &event)
		return r.endFailedTerm(result.routers(), event)
	}
	if evidence := result.renewalEvidence(); evidence != nil {
		hold := evidence.hold(now, r.request.Lifetime)
		r.term.pending = &renewalHold{routers: result.routers(), hold: hold}
		event.CreationHold = max(0, hold.expires.Sub(now))
	}
	if result.Status == RenewalUnconfirmed {
		event.RetryAfter = r.term.backoff(now)
		if event.RetryAfter == 0 {
			event.Kind = "lease-renewal-exhausted"
		} else {
			event.Kind = "lease-renewal-backoff"
		}
	} else {
		r.term.renewAt = now.Add(a.config.OperationTimeout)
	}
	return event
}
