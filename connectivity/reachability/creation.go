package reachability

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"
)

// A control address can expose multiple protocols or WAN services for the
// same rule. Unknown routers cannot establish independence from a pending write.
type creationRouter interface {
	CreationRouter() netip.Addr
}

// Dynamic gateways resolve their servers after selection. Pass an immutable
// exclusion list so late DHCP results cannot redirect a write to a held router.
type multiRouterGateway interface {
	CreateExcluding(context.Context, Request, []netip.Addr) (Lease, error)
}

type gatewayCandidate struct {
	Gateway
	router netip.Addr
	index  int
}

func gatewayCandidates(gateways []Gateway) []gatewayCandidate {
	candidates := make([]gatewayCandidate, len(gateways))
	for i, gateway := range gateways {
		candidate := gatewayCandidate{Gateway: gateway, index: i}
		if router, ok := gateway.(creationRouter); ok {
			candidate.router = router.CreationRouter().Unmap()
		}
		candidates[i] = candidate
	}
	return candidates
}

// Exhaustion belongs to a discovery pass. A skipped router stays eligible
// after its hold, even when every other candidate has already been tried.
type creationPlan struct {
	startAt time.Time
	tried   []bool
}

func (p *creationPlan) reset() { clear(p.tried) }

func (p *creationPlan) exhaust() {
	for i := range p.tried {
		p.tried[i] = true
	}
}

// A write may outlive all demand for the socket. Keep only the exclusion,
// never a lease, a worker, or an entry in the active resource budget.
type creationHolds map[netip.Addr]map[resourceKey]time.Time

func (holds creationHolds) prune(now time.Time, retiredThrough uint64) {
	for router, records := range holds {
		for key, until := range records {
			if key.endpoint.Generation <= retiredThrough || (!until.IsZero() && !now.Before(until)) {
				delete(records, key)
			}
		}
		if len(records) == 0 {
			delete(holds, router)
		}
	}
}

func (holds creationHolds) excluded(key resourceKey) []netip.Addr {
	var excluded []netip.Addr
	for target, records := range holds {
		// Fail closed for a saturated router instead of evicting evidence.
		// At most one already admitted pass (Capacity workers) can overshoot.
		if _, held := records[key]; held || len(records) >= DefaultCapacity {
			excluded = append(excluded, target)
		}
	}
	return excluded
}

func (holds creationHolds) record(key resourceKey, router netip.Addr, now time.Time, duration time.Duration) {
	if holds[router] == nil {
		holds[router] = make(map[resourceKey]time.Time)
	}
	var until time.Time
	if duration > 0 {
		until = now.Add(duration)
	}
	holds[router][key] = until
}

func (a *Authority) operationDue(key resourceKey, r *resource, now time.Time) (*gatewayCandidate, []netip.Addr) {
	if r.gateway != nil {
		if now.Before(r.term.renewAt) {
			return nil, nil
		}
		return r.gateway, nil
	}
	if now.Before(r.creation.startAt) {
		return nil, nil
	}
	excluded := a.holds.excluded(key)
	if slices.Contains(excluded, netip.Addr{}) {
		return nil, nil
	}
	for i, tried := range r.creation.tried {
		if tried {
			continue
		}
		candidate := &a.gateways[i]
		if len(excluded) == 0 || (candidate.router.IsValid() && !slices.Contains(excluded, candidate.router)) {
			return candidate, nil
		}
		if _, ok := candidate.Gateway.(multiRouterGateway); ok {
			return candidate, excluded
		}
	}
	return nil, nil
}

func (g *gatewayCandidate) create(ctx context.Context, request Request, excluded []netip.Addr) (Lease, error) {
	if dynamic, ok := g.Gateway.(multiRouterGateway); ok && len(excluded) > 0 {
		return dynamic.CreateExcluding(ctx, request, excluded)
	}
	return g.Create(ctx, request)
}

// Only terminal failures consume a candidate. A canceled read can be retried
// by a surviving owner, but cancellation cannot resolve an uncertain write.
func (a *Authority) failOperation(key resourceKey, r *resource, result gatewayResult, now time.Time) (Event, bool) {
	err, candidate := result.err, result.gateway
	uncertain := errors.Is(err, ErrCreationUnconfirmed)
	canceledProbe := errors.Is(err, context.Canceled) && !uncertain
	event := Event{Kind: "lease-failed", Endpoint: key.endpoint, Scope: key.scope, Error: err}
	if candidate.router.IsValid() {
		event.GatewayID = candidate.router.String()
	}
	switch {
	case r.gateway != nil:
		event = r.failRenewal(err, now, a.config.OperationTimeout)
	case r.refreshPending:
		r.creation.reset()
		r.refreshPending = false
	case !uncertain && !canceledProbe:
		r.creation.tried[candidate.index] = true
	}
	if uncertain && !a.closed && key.endpoint.Generation > a.retiredThrough {
		duration := r.request.Lifetime
		if mapping, ok := errors.AsType[*UnconfirmedMapping](err); ok {
			duration = mapping.Lifetime
		}
		a.holds.record(key, candidate.router, now, duration)
		event.Kind = "lease-creation-unconfirmed"
		event.CreationHold = duration
		if duration == 0 {
			event.Kind = "lease-permanent-rollback-failed"
		}
	}
	// Do not spin on a canceled probe. The maintenance tick will pick it
	// up if demand survives. An independent fallback need not wait for it.
	if result.oldGateway != nil || canceledProbe {
		return event, false
	}
	next, _ := a.operationDue(key, r, now)
	return event, next != nil
}
