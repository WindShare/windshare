package reachability

import (
	"context"
	"errors"
	"time"
)

// Cleanup must outlive the demand that authorized the write without extending
// shutdown to await a lease expiry or a second gateway round trip.
func revoke(ctx context.Context, gateway Gateway, request Request, lease Lease, timeout time.Duration) error {
	operation, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return gateway.Delete(operation, request, lease)
}

// RollbackInvalidGrant retires an unusable grant. Its lifetime may exceed the
// requested term even though the address cannot be published.
func RollbackInvalidGrant(ctx context.Context, gateway Gateway, request Request, lease Lease, timeout time.Duration) LeaseResult {
	err := revoke(ctx, gateway, request, lease, timeout)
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
	event := Event{Kind: "lease-revoked", Endpoint: key.endpoint, Scope: key.scope, GatewayID: r.lease.GatewayID}
	if err := revoke(ctx, r.gateway, r.request, r.lease, a.config.OperationTimeout); err != nil {
		event.Kind = "lease-revocation-unconfirmed"
		event.Error = err
		a.mu.Lock()
		event.CreationHold = a.preserveMapping(key, r.term, a.config.Now())
		a.mu.Unlock()
	}
	a.emit(event)
	a.signal()
}

// A permanent observation has no deadline and keeps its original vacancy check.
func (h creationHold) outlasts(until time.Time) bool {
	return !until.IsZero() && (h.expires.IsZero() || h.expires.After(until))
}

// Caller holds a.mu. Evidence survives the handle without retaining the active
// resource or charging a new allocation attempt to a later demand.
func (a *Authority) preserveMapping(key resourceKey, term leaseTerm, now time.Time) time.Duration {
	if a.closed || key.endpoint.Generation <= a.retiredThrough {
		return 0
	}
	hold := creationHold{expires: term.mappingUntil}
	if term.pending != nil && term.pending.outlasts(term.mappingUntil) {
		hold = *term.pending
	}
	if !hold.expires.IsZero() && !hold.expires.After(now) {
		return 0
	}
	a.holds.put(holdKey{resourceKey: key}, term.routers, hold)
	return max(0, hold.expires.Sub(now))
}
