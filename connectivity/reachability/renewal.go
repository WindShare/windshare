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
	// The discovery catalog can change before release. Only the original
	// responder and its aliases identify the mapping we might leave behind.
	routers      RouterGroup
	mappingUntil time.Time
	pending      *creationHold
}

func (result gatewayResult) confirmedTerm(received time.Time) leaseTerm {
	// The grant could have taken effect anywhere between request and reply.
	// Publish only through the earliest expiry, avoid duplicate writes through
	// the latest. Neither deadline moves when cleanup takes time.
	lifetime := result.Lease.Lifetime
	return leaseTerm{
		expires: result.issued.Add(lifetime), renewAt: result.issued.Add(lifetime / 2),
		routers: result.routers(), mappingUntil: received.Add(lifetime),
	}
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
	return r.endFailedTerm(r.term.routers, Event{
		Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: r.lease.GatewayID,
		CreationHold: a.preserveMapping(key, r.term, now),
	})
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
		if len(result.Router.Group) > 0 {
			r.term.routers = result.Router.Group
		}
		if r.term.pending == nil || hold.outlasts(r.term.pending.expires) {
			r.term.pending = &hold
		}
		event.CreationHold = max(0, r.term.pending.expires.Sub(now))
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
