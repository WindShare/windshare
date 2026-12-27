package reachability

import (
	"net/netip"
	"time"
)

// The last attempt still fits inside the second half of a default lease,
// leaving room for gateway latency. Shorter terms can exhaust time first.
const (
	initialRenewalBackoff = 2 * time.Second
	maxRenewalBackoff     = 20 * time.Second
	maxUnconfirmedRetries = 5
)

// A term exists only while we have a handle. The publication deadline,
// duplicate-write exclusion and retry schedule answer different questions.
type leaseTerm struct {
	claim       *mappingClaim
	grant       *mappingGrant
	gateway     *gatewayCandidate
	lease       Lease
	confirmedAt time.Time
	expires     time.Time
	mapping     mappingRecord
	renewal     renewalPlan
}

// A port may be re-granted with the same tuple and protocol identifiers.
// Only uninterrupted renewals share the original ICE selection's identity.
type mappingGrant struct {
	router netip.Addr
}

func (p *creationPlan) grantFor(result *gatewayResult, received time.Time) *mappingGrant {
	router := result.gateway.route()
	if _, discovered := result.gateway.Gateway.(discoveryGateway); discovered {
		// DHCP can provision a server independent of its discovery route,
		// even at the same IP. Use the offer admitted for this write.
		slot := p.slotFor(result.gateway)
		if slot == nil || slot.discovery.current.Source != DefaultRouterFallback || result.Router.Server.Addr() != router {
			return nil
		}
	}
	if selected := result.Router; selected.Server.IsValid() || len(selected.Group) != 0 {
		server := selected.Server.Addr()
		if len(selected.Group) != 1 || selected.Group[0] != server || router.IsValid() && router != server {
			return nil
		}
		router = server
	}
	if !router.IsValid() {
		return nil
	}
	previous := result.previous
	if previous.live(received) && previous.grant != nil && previous.grant.router == router &&
		result.Restart == nil && previous.gateway == result.gateway &&
		previous.lease.External == result.Lease.External && previous.lease.GatewayID == result.Lease.GatewayID &&
		previous.lease.ResourceID == result.Lease.ResourceID {
		return previous.grant
	}
	return &mappingGrant{router: router}
}

type renewalPlan struct {
	at       time.Time
	backoffs int
}

func (result gatewayResult) confirmedTerm(received time.Time) *leaseTerm {
	// The grant could have taken effect anywhere between request and reply.
	// Publish through the earliest expiry and exclude duplicates through the latest.
	lifetime := result.Lease.Lifetime
	return &leaseTerm{
		gateway: result.gateway, lease: result.Lease, confirmedAt: received,
		expires: result.issued.Add(lifetime),
		mapping: mappingRecord{routers: result.routers(), grantUntil: received.Add(lifetime)},
		renewal: renewalPlan{at: result.issued.Add(lifetime / 2)},
	}
}

// The router confirmed the write, so only its reported lifetime bounds
// duplicate creation. The expired handle cannot authorize a rollback.
func (result gatewayResult) expiredGrantResult() LeaseResult {
	return LeaseResult{
		Status: LeaseLost, Router: result.Router, Restart: result.Restart, Err: ErrLeaseLost,
		Outstanding: &MappingEvidence{Source: expiredGrant, Lifetime: result.Lease.Lifetime},
	}
}

func (t *leaseTerm) live(now time.Time) bool {
	return t != nil && now.Before(t.expires)
}

func (t *leaseTerm) canRenew(now time.Time) bool {
	return t.live(now) || t.lease.Renewal == ReapplyMapping
}

// A sibling has observed a new gateway epoch. The old grant and its
// evidence are gone, but the protocol identity can recover the same MAP.
func (t *leaseTerm) invalidate(now time.Time) {
	t.expires = now
	t.mapping = mappingRecord{routers: t.mapping.routers, grantUntil: now}
	t.renewal = renewalPlan{at: now}
}

func (p *renewalPlan) backoff(now, expires time.Time) time.Duration {
	p.backoffs++
	if p.backoffs <= maxUnconfirmedRetries {
		delay := min(initialRenewalBackoff<<(p.backoffs-1), maxRenewalBackoff)
		if next := now.Add(delay); next.Before(expires) {
			p.at = next
			return delay
		}
	}
	// Exhaustion stops writes but leaves the original lease usable until expiry.
	p.at = expires
	return 0
}

func (a *Authority) expireRenewal(key resourceKey, r *resource, now time.Time, cause error) Event {
	term := r.term
	event := Event{
		Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: term.lease.GatewayID, Error: cause,
		CreationHold: a.preserveMapping(key, term.mapping, now),
	}
	// Give other routers one window at expiry. A delayed pass (e.g. after
	// sleep) must not restart a wait that has already elapsed.
	budget := r.groupRecovery(term.mapping.routers)
	budget.retryAt = term.expires.Add(a.config.OperationTimeout)
	if delay := budget.retryAt.Sub(now); delay > event.CreationHold {
		event.RetryAfter = delay
	}
	return r.endFailedTerm(budget, event)
}

// Retiring the handle is the single charge point, whether a renewal
// proved loss immediately or remained unresolved through expiry.
func (r *resource) endFailedTerm(budget *mappingRecovery, event Event) Event {
	budget.failedTerms++
	if budget.exhausted() {
		event.Kind = recoveryExhaustedEvent
		event.RetryAfter = 0
	}
	r.term.claim.forget()
	r.term = nil
	r.creation.reset()
	return event
}

// A transient failure cannot erase evidence of an ambiguous reply.
// Retries against a live handle never spend reinstallation attempts.
func (a *Authority) failRenewal(key resourceKey, r *resource, result gatewayResult, now time.Time) Event {
	term := r.term
	event := Event{Kind: "lease-failed", Endpoint: key.endpoint, Scope: key.scope, GatewayID: term.lease.GatewayID, Error: result.Err}
	if result.Status == LeaseLost {
		if len(result.RejectedPorts) > 0 {
			// Refusing the port ends the grant. A previous unanswered renewal
			// could still arrive, so its original deadline survives separately.
			a.retainRejections(key, result, now)
			event.Kind = "lease-port-rejected"
			event.ExternalPort = term.lease.External.Port()
			term.mapping.grantUntil = now
			event.CreationHold = a.preserveMapping(key, term.mapping, now)
		}
		a.retainConstraints(key, result, now, &event)
		return r.endFailedTerm(r.groupRecovery(result.routers()), event)
	}
	if evidence := result.Outstanding; evidence != nil {
		term.mapping.observe(result.Router.Group, evidence.hold(now, r.request.Lifetime))
		event.CreationHold = max(0, term.mapping.hold().expires.Sub(now))
	}
	// A MAP may reuse its stable identity once after expiry. Failure ends
	// this term even when the reply did not settle the last write.
	if !term.live(now) {
		return a.expireRenewal(key, r, now, result.Err)
	}
	if result.Retry == RetryWithBackoff {
		event.RetryAfter = term.renewal.backoff(now, term.expires)
		if event.RetryAfter == 0 {
			event.Kind = "lease-renewal-exhausted"
		} else {
			event.Kind = "lease-renewal-backoff"
		}
	} else {
		term.renewal.at = minTime(now.Add(a.config.OperationTimeout), term.expires)
	}
	return event
}
