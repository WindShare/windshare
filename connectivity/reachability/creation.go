package reachability

import (
	"context"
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
	CreateOn(context.Context, Request, []RouterGroup) LeaseResult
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

// History can only help a candidate that is still waiting for this router.
// A resolved discovery target may have several aliases for a single server.
func (p *creationPlan) waitingFor(addr netip.Addr) bool {
	for _, target := range p.pending {
		if target.gateway == nil {
			continue
		}
		if target.gateway.router == addr || slices.ContainsFunc(target.groups, func(group RouterGroup) bool {
			return slices.Contains(group, addr)
		}) {
			return true
		}
	}
	return false
}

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

func (router routerKey) onRoute(key resourceKey) bool {
	return router.generation == key.endpoint.Generation && router.egress == key.endpoint.Egress
}

// A write may outlive all demand for the socket. Keep only the exclusion,
// never a lease, a worker, or an entry in the active resource budget.
type creationHolds map[routerKey]routerHolds
type routerHolds map[resourceKey]creationHold

func (records routerHolds) saturated() bool { return len(records) >= DefaultCapacity }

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
		if !router.onRoute(key) {
			continue
		}
		// Fail closed for a saturated router instead of evicting evidence.
		// At most one already admitted pass (Capacity workers) can overshoot.
		if _, held := records[key]; held || records.saturated() {
			excluded = append(excluded, router.addr)
		}
	}
	return excluded
}

// A matching entry may predate an unacknowledged write. Only an
// attributed rule can establish a shorter actual term.
func (m MappingEvidence) holdDuration(requested time.Duration) time.Duration {
	switch {
	case m.Source == UnknownWrite:
		return requested
	case m.Source == UnattributedEntry && m.Lifetime > 0:
		return max(requested, m.Lifetime)
	default:
		return m.Lifetime
	}
}

func (m MappingEvidence) hold(now time.Time, requested time.Duration) creationHold {
	if duration := m.holdDuration(requested); duration > 0 {
		return creationHold{expires: now.Add(duration)}
	}
	return creationHold{checkAbsent: m.CheckAbsent, checkAfter: now.Add(requested)}
}

func (holds creationHolds) put(key resourceKey, group RouterGroup, hold creationHold) {
	// Another protocol may expose only one address of the original server.
	for _, addr := range group {
		router := key.router(addr)
		if holds[router] == nil {
			holds[router] = make(routerHolds)
		}
		holds[router][key] = hold
	}
}

func (holds creationHolds) record(key resourceKey, group RouterGroup, now time.Time, requested time.Duration, mapping MappingEvidence) (string, time.Duration) {
	hold := mapping.hold(now, requested)
	holds.put(key, group, hold)
	if !hold.expires.IsZero() {
		return "lease-write-unconfirmed", hold.expires.Sub(now)
	}
	if mapping.Source == FailedMappingRollback {
		return "lease-permanent-rollback-failed", 0
	}
	return "lease-permanent-unconfirmed", 0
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
	for router, budget := range r.recovery {
		if budget.blocked(now) && !slices.Contains(excluded, router) {
			excluded = append(excluded, router)
		}
	}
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

func (t creationTarget) create(ctx context.Context, request Request, excluded []netip.Addr) (LeaseResult, creationBatch) {
	var batch creationBatch
	dynamic, ok := t.gateway.Gateway.(multiRouterGateway)
	if !ok {
		return t.gateway.Create(ctx, request), batch
	}
	groups := t.groups
	if len(groups) == 0 {
		var err error
		groups, err = dynamic.CreationGroups(request)
		if err != nil {
			return Failed(err), batch
		}
	}
	if len(excluded) == 0 {
		batch.ready = groups
		return dynamic.CreateOn(ctx, request, groups), batch
	}
	for _, group := range groups {
		if group.blocked(excluded) {
			batch.deferred = append(batch.deferred, group)
		} else {
			batch.ready = append(batch.ready, group)
		}
	}
	if batch.allDeferred() {
		return LeaseResult{}, batch
	}
	return dynamic.CreateOn(ctx, request, batch.ready), batch
}

// An unresolved write ends the batch at the responding server. Keep it
// for recovery, plus untried servers, without replaying earlier failures.
func (b creationBatch) remaining(responder netip.Addr) []RouterGroup {
	for i, group := range b.ready {
		if slices.Contains(group, responder) {
			return append(b.deferred, b.ready[i:]...)
		}
	}
	return b.deferred
}

// Static gateways describe their router up front. A discovery client can
// identify it only after an operation has picked a server.
func (result gatewayResult) routers() RouterGroup {
	if len(result.Router.Group) > 0 {
		return result.Router.Group
	}
	return RouterGroup{result.gateway.router}
}

// Only terminal failures consume a candidate. A canceled read can be retried
// by a surviving owner, but cancellation cannot resolve an uncertain write.
func (a *Authority) finishWithoutLease(key resourceKey, r *resource, result gatewayResult, now time.Time) (Event, bool) {
	candidate := result.gateway
	event := Event{Kind: "lease-failed", Endpoint: key.endpoint, Scope: key.scope, Error: result.Err}
	if candidate.router.IsValid() {
		event.GatewayID = candidate.router.String()
	}
	switch {
	case result.oldGateway != nil:
		event = r.failRenewal(result, now, a.config.OperationTimeout)
		if r.gateway != nil {
			// Retries against a live handle never spend reallocation attempts.
			return event, false
		}
	case r.refreshPending:
		r.creation.reset()
		r.refreshPending = false
	case result.Outstanding != nil && len(result.Router.Group) > 0:
		r.creation.advance(candidate, result.batch.remaining(result.Router.Server.Addr()))
	case result.Outstanding == nil && !result.interrupted:
		r.creation.advance(candidate, result.batch.deferred)
	}
	if result.batch.allDeferred() {
		event.Kind = "lease-creation-deferred"
	}
	if result.Outstanding != nil && !a.closed && key.endpoint.Generation > a.retiredThrough {
		group := result.routers()
		if result.Router.Server.IsValid() {
			event.GatewayID = result.Router.Server.String()
		}
		event.Kind, event.CreationHold = a.holds.record(key, group, now, r.request.Lifetime, *result.Outstanding)
		budget := r.groupRecovery(group)
		delay := budget.recordFailure(now)
		if budget.exhausted() {
			event.Kind = "lease-mapping-recovery-exhausted"
		} else if event.CreationHold > 0 && delay > event.CreationHold {
			event.RetryAfter = delay
		}
	}
	// Do not spin on a canceled probe. The maintenance tick will pick it
	// up if demand survives. An independent fallback need not wait for it.
	if result.oldGateway != nil || (result.interrupted && result.Outstanding == nil) {
		return event, false
	}
	next, _ := a.operationDue(key, r, now)
	return event, next.gateway != nil
}
