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
	term := r.term
	event := Event{Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: term.lease.GatewayID}
	now := a.config.Now()
	// A delayed grant or a cleanup grace period can outlive ownership.
	// Stable MAP identity only permits recovery while demand continues.
	if term.live(now) {
		timeout := min(a.config.OperationTimeout, term.expires.Sub(now))
		event.Error = revoke(ctx, term.gateway, r.request, term.lease, timeout)
		event.Kind = "lease-revoked"
		if event.Error != nil {
			event.Kind = "lease-revocation-unconfirmed"
		}
	}
	if !term.live(now) || event.Error != nil {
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
