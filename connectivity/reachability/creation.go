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

// RouterGroup contains alternative control addresses for one logical server.
// A hold on any alias applies to the whole group.
type RouterGroup []netip.Addr

func (group RouterGroup) blocked(excluded []netip.Addr) bool {
	return slices.ContainsFunc(excluded, func(addr netip.Addr) bool {
		return slices.Contains(group, addr)
	})
}

type multiRouterGateway interface {
	CreationGroups(Request) ([]RouterGroup, error)
	CreateOn(context.Context, Request, []RouterGroup) (Lease, error)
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

// Each slot starts with the whole gateway. Once resolved, only untried
// groups remain. Holds live outside the plan and can outlast the resource.
type creationTarget struct {
	gateway *gatewayCandidate
	groups  []RouterGroup
}

type creationPlan struct {
	startAt time.Time
	catalog []gatewayCandidate
	pending []creationTarget
}

func newCreationPlan(startAt time.Time, gateways []gatewayCandidate) creationPlan {
	p := creationPlan{startAt: startAt, catalog: gateways, pending: make([]creationTarget, len(gateways))}
	p.reset()
	return p
}

func (p *creationPlan) reset() {
	for i := range p.catalog {
		p.pending[i] = creationTarget{gateway: &p.catalog[i]}
	}
}

func (p *creationPlan) exhaust() { clear(p.pending) }

func (p *creationPlan) advance(gateway *gatewayCandidate, deferred []RouterGroup) {
	if len(deferred) == 0 {
		p.pending[gateway.index] = creationTarget{}
		return
	}
	p.pending[gateway.index] = creationTarget{gateway: gateway, groups: deferred}
}

func (t creationTarget) eligible(excluded []netip.Addr) bool {
	if t.gateway == nil {
		return false
	}
	if len(excluded) == 0 {
		return true
	}
	if len(t.groups) != 0 {
		return slices.ContainsFunc(t.groups, func(group RouterGroup) bool { return !group.blocked(excluded) })
	}
	if _, dynamic := t.gateway.Gateway.(multiRouterGateway); dynamic {
		return true
	}
	router := t.gateway.router
	return router.IsValid() && !slices.Contains(excluded, router)
}

// Different uplinks can reuse a gateway address, and interface indices can
// be recycled after a network change. Control protocols on one route may
// write the same rule, so they share a single limit.
type routerKey struct {
	generation uint64
	egress     string
	addr       netip.Addr
}

func (key resourceKey) router(addr netip.Addr) routerKey {
	return routerKey{generation: key.endpoint.Generation, egress: key.endpoint.Egress, addr: addr.Unmap()}
}

// A write may outlive all demand for the socket. Keep only the exclusion,
// never a lease, a worker, or an entry in the active resource budget.
type creationHolds map[routerKey]map[resourceKey]creationHold

func (holds creationHolds) prune(now time.Time, retiredThrough uint64) {
	for router, records := range holds {
		if router.generation <= retiredThrough {
			delete(holds, router)
			continue
		}
		for key, hold := range records {
			if !hold.expires.IsZero() && !now.Before(hold.expires) {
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
	for router, records := range holds {
		if router.generation != key.endpoint.Generation || router.egress != key.endpoint.Egress {
			continue
		}
		// Fail closed for a saturated router instead of evicting evidence.
		// At most one already admitted pass (Capacity workers) can overshoot.
		if _, held := records[key]; held || len(records) >= DefaultCapacity {
			excluded = append(excluded, router.addr)
		}
	}
	return excluded
}

func (holds creationHolds) record(key resourceKey, addr netip.Addr, now time.Time, requested time.Duration, failure error) (string, time.Duration) {
	router := key.router(addr)
	records := holds[router]
	if records == nil {
		records = make(map[resourceKey]creationHold)
		holds[router] = records
	}
	duration := requested
	if mapping, ok := errors.AsType[*UnconfirmedMapping](failure); ok {
		if mapping.Lifetime == 0 {
			records[key] = creationHold{checkAbsent: mapping.CheckAbsent, checkAfter: now.Add(requested)}
			if mapping.Evidence == FailedMappingRollback {
				return "lease-permanent-rollback-failed", 0
			}
			return "lease-permanent-unconfirmed", 0
		}
		duration = mapping.Lifetime
		// A matching entry may predate an unacknowledged write. Only a
		// positively attributed rule can establish a shorter actual term.
		if mapping.Evidence == UnattributedEntry {
			duration = max(requested, duration)
		}
	}
	records[key] = creationHold{expires: now.Add(duration)}
	return "lease-creation-unconfirmed", duration
}

func (a *Authority) operationDue(key resourceKey, r *resource, now time.Time) (creationTarget, []netip.Addr) {
	if r.gateway != nil {
		if now.Before(r.term.renewAt) {
			return creationTarget{}, nil
		}
		return creationTarget{gateway: r.gateway}, nil
	}
	if now.Before(r.creation.startAt) {
		return creationTarget{}, nil
	}
	excluded := a.holds.excluded(key)
	if slices.Contains(excluded, netip.Addr{}) {
		return creationTarget{}, nil
	}
	for _, target := range r.creation.pending {
		if target.eligible(excluded) {
			return target, excluded
		}
	}
	return creationTarget{}, nil
}

// Partition before the first probe so a slow independent server cannot
// consume a held group later in DHCP order. Ready groups share one deadline.
type creationBatch struct {
	ready, deferred []RouterGroup
}

func (b creationBatch) allDeferred() bool {
	return len(b.ready) == 0 && len(b.deferred) > 0
}

func (t creationTarget) create(ctx context.Context, request Request, excluded []netip.Addr) (Lease, creationBatch, error) {
	var batch creationBatch
	dynamic, ok := t.gateway.Gateway.(multiRouterGateway)
	if !ok || (len(t.groups) == 0 && len(excluded) == 0) {
		lease, err := t.gateway.Create(ctx, request)
		return lease, batch, err
	}
	groups := t.groups
	if len(groups) == 0 {
		var err error
		groups, err = dynamic.CreationGroups(request)
		if err != nil {
			return Lease{}, batch, err
		}
	}
	for _, group := range groups {
		if group.blocked(excluded) {
			batch.deferred = append(batch.deferred, group)
		} else {
			batch.ready = append(batch.ready, group)
		}
	}
	if batch.allDeferred() {
		return Lease{}, batch, nil
	}
	lease, err := dynamic.CreateOn(ctx, request, batch.ready)
	return lease, batch, err
}

// Only terminal failures consume a candidate. A canceled read can be retried
// by a surviving owner, but cancellation cannot resolve an uncertain write.
func (a *Authority) finishWithoutLease(key resourceKey, r *resource, result gatewayResult, now time.Time) (Event, bool) {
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
		r.creation.advance(candidate, result.batch.deferred)
	}
	if result.batch.allDeferred() {
		event.Kind = "lease-creation-deferred"
	}
	if uncertain && !a.closed && key.endpoint.Generation > a.retiredThrough {
		event.Kind, event.CreationHold = a.holds.record(key, candidate.router, now, r.request.Lifetime, err)
	}
	// Do not spin on a canceled probe. The maintenance tick will pick it
	// up if demand survives. An independent fallback need not wait for it.
	if result.oldGateway != nil || canceledProbe {
		return event, false
	}
	next, _ := a.operationDue(key, r, now)
	return event, next.gateway != nil
}
