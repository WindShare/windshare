package reachability

import (
	"context"
	"errors"
	"time"
)

// Cleanup must outlive the demand that authorized the write without extending
// shutdown to await a lease expiry or a second gateway round trip.
func (term *leaseTerm) revoke(ctx context.Context, request Request, timeout time.Duration) error {
	operation, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := term.claim.begin(operation, term); err != nil {
		term.claim.forget()
		return err
	}
	defer term.claim.finish(nil)
	term.claim.forget()
	return term.gateway.Delete(operation, request, term.lease)
}

// RollbackInvalidGrant retires an unusable grant. Its lifetime may exceed the
// requested term even though the address cannot be published.
func RollbackInvalidGrant(ctx context.Context, gateway Gateway, request Request, lease Lease, timeout time.Duration) LeaseResult {
	// The creating operation still holds the endpoint through rollback.
	operation, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	err := gateway.Delete(operation, request, lease)
	cause := errors.Join(ErrLeaseLost, ErrInvalidResponse, err)
	if err == nil {
		return Lost(cause)
	}
	if lease.Lifetime <= 0 {
		return UnresolvedWrite(MappingEvidence{Source: UnknownWrite}, cause)
	}
	return UnresolvedWrite(MappingEvidence{Source: FailedMappingRollback, Lifetime: lease.Lifetime}, cause)
}

func (a *Authority) releaseLease(ctx context.Context, key resourceKey, r *resource) {
	term := r.term
	event := Event{Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: term.lease.GatewayID}
	now := a.config.Now()
	// A delayed grant or a cleanup grace period can outlive ownership.
	// Stable MAP identity only permits recovery while demand continues.
	if !term.live(now) {
		term.claim.forget()
	} else {
		timeout := min(a.config.OperationTimeout, term.expires.Sub(now))
		switch err := term.revoke(ctx, r.request, timeout); {
		case err == nil:
			event.Kind = "lease-revoked"
		case errors.Is(err, errMappingSuperseded):
			event.Kind = "lease-superseded"
		default:
			event.Error = err
			event.Kind = "lease-revocation-unconfirmed"
		}
	}
	if !r.retired && (!term.live(now) || event.Error != nil) {
		a.mu.Lock()
		event.CreationHold = a.preserveMapping(key, term.mapping, a.config.Now())
		a.mu.Unlock()
	}
	a.emit(event)
	a.signal()
}

// The discovery catalog can change before release. Keep the responder
// and its aliases with the longest possible lifetime of the original rule.
type mappingRecord struct {
	routers    RouterGroup
	grantUntil time.Time
	pending    *creationHold
}

// A new observation can extend the possible lifetime, never shorten it.
// Permanent observations keep their exact vacancy check.
func (h creationHold) outlasts(until time.Time) bool {
	return !until.IsZero() && (h.expires.IsZero() || h.expires.After(until))
}

func (m *mappingRecord) observe(group RouterGroup, hold creationHold) {
	if len(group) > 0 {
		m.routers = group
	}
	if m.pending == nil || hold.outlasts(m.pending.expires) {
		m.pending = &hold
	}
}

func (m mappingRecord) hold() creationHold {
	if m.pending != nil && m.pending.outlasts(m.grantUntil) {
		return *m.pending
	}
	return creationHold{expires: m.grantUntil}
}

// Caller holds a.mu. Evidence survives the handle without retaining the active
// resource or charging a new allocation attempt to a later demand.
func (a *Authority) preserveMapping(key resourceKey, mapping mappingRecord, now time.Time) time.Duration {
	if a.closed || key.endpoint.Generation <= a.retiredThrough {
		return 0
	}
	hold := mapping.hold()
	if !hold.expires.IsZero() && !hold.expires.After(now) {
		return 0
	}
	a.holds.put(holdKey{resourceKey: key}, mapping.routers, hold)
	return max(0, hold.expires.Sub(now))
}
