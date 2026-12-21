package reachability

import (
	"errors"
	"time"
)

// The last attempt still fits inside the second half of a default lease,
// leaving room for gateway latency. Shorter terms can exhaust time first.
const (
	initialRenewalBackoff = 2 * time.Second
	maxRenewalBackoff     = 20 * time.Second
	maxUnconfirmedRetries = 5
)

type leaseTerm struct {
	expires     time.Time
	renewAt     time.Time
	unconfirmed int
}

func confirmedTerm(issued time.Time, lifetime time.Duration) leaseTerm {
	// Response latency must never extend the permission granted by the gateway.
	return leaseTerm{expires: issued.Add(lifetime), renewAt: issued.Add(lifetime / 2)}
}

func (t leaseTerm) unconfirmedExpired(now time.Time) bool {
	return t.unconfirmed > 0 && !now.Before(t.expires)
}

func (t *leaseTerm) backoff(now time.Time) time.Duration {
	t.unconfirmed++
	if t.unconfirmed <= maxUnconfirmedRetries {
		delay := min(initialRenewalBackoff<<(t.unconfirmed-1), maxRenewalBackoff)
		if next := now.Add(delay); next.Before(t.expires) {
			t.renewAt = next
			return delay
		}
	}
	// Exhaustion stops writes but leaves the original lease usable until expiry.
	t.renewAt = t.expires
	return 0
}

func (r *resource) forgetLease() {
	r.gateway = nil
	r.lease = Lease{}
	r.term = leaseTerm{}
	r.nextGateway = 0
	r.refreshPending = false
}

// Caller holds a.mu. A transient failure cannot erase evidence of an
// ambiguous reply. Only a confirmed new term resets the retry budget.
func (a *Authority) failResource(r *resource, stillNeeded bool, err error, now time.Time) Event {
	event := Event{Kind: "lease-failed", Endpoint: r.request.Endpoint, Scope: r.request.Scope, GatewayID: r.lease.GatewayID, Error: err}
	switch {
	case r.gateway == nil:
		r.failCreation(stillNeeded, err)
		if errors.Is(err, ErrCreationUnconfirmed) {
			// The gateway may have installed the rule just before the reply
			// was lost. Its requested lifetime bounds the replay hold.
			r.createAfter = now.Add(r.request.Lifetime)
			event.Kind = "lease-creation-unconfirmed"
			event.RetryAfter = r.request.Lifetime
		}
	case errors.Is(err, ErrLeaseLost):
		r.forgetLease()
	case errors.Is(err, ErrRenewalUnconfirmed):
		event.RetryAfter = r.term.backoff(now)
		if event.RetryAfter == 0 {
			event.Kind = "lease-renewal-exhausted"
		} else {
			event.Kind = "lease-renewal-backoff"
		}
	default:
		r.term.renewAt = now.Add(a.config.OperationTimeout)
	}
	return event
}
