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

// RouterBatch is the admitted part of one probe window. A continuation
// still needs enough time for a reply, even at its first remaining server.
type RouterBatch struct {
	Groups []RouterGroup
	until  time.Time
}

func (b RouterBatch) Continuing() bool { return !b.until.IsZero() }

type multiRouterGateway interface {
	CreationGroups(Request) ([]RouterGroup, error)
	CreateOn(context.Context, Request, RouterBatch) LeaseResult
}

type gatewayCandidate struct {
	Gateway
	router netip.Addr
}

func gatewayCandidates(gateways []Gateway) []gatewayCandidate {
	gateways = gateways[:min(len(gateways), DefaultCapacity)]
	candidates := make([]gatewayCandidate, len(gateways))
	for i, gateway := range gateways {
		candidate := gatewayCandidate{Gateway: gateway}
		if router, ok := gateway.(creationRouter); ok {
			candidate.router = router.CreationRouter().Unmap()
		}
		candidates[i] = candidate
	}
	return candidates
}

// A continuation belongs to the current operation, even if cancellation
// hands the remaining time to a surviving owner. Deferred groups can
// start a new window once their holds lift.
type creationTarget struct {
	gateway       *gatewayCandidate
	groups        []RouterGroup
	continuation  *RouterBatch
	excludedPorts []ServicePort
}

// A slot belongs to a request's fallback order. Its position is independent
// of the index of its gateway in any particular discovery snapshot.
type creationSlot struct {
	candidate *gatewayCandidate
	pending   creationTarget
	discovery discoveryProgress
}

type creationPlan struct {
	startAt        time.Time
	slots          []creationSlot
	refreshPending bool
}

func newCreationPlan(startAt time.Time, gateways []gatewayCandidate, req Request) creationPlan {
	p := creationPlan{startAt: startAt, slots: planGateways(gateways, req)}
	p.reset()
	return p
}

func (p *creationPlan) reset() {
	p.refreshPending = p.hasDiscovery()
	for i := range p.slots {
		slot := &p.slots[i]
		slot.discovery = discoveryProgress{}
		slot.pending = creationTarget{gateway: slot.candidate}
	}
}

func (p *creationPlan) slotFor(gateway *gatewayCandidate) *creationSlot {
	for i := range p.slots {
		if p.slots[i].candidate == gateway {
			return &p.slots[i]
		}
	}
	return nil
}

// History can only help a candidate that is still waiting for this router.
// A resolved discovery target may have several aliases for a single server.
func (p *creationPlan) waitingFor(addr netip.Addr) bool {
	for i := range p.slots {
		target := &p.slots[i].pending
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
	slot := p.slotFor(gateway)
	if len(deferred) == 0 {
		slot.pending = creationTarget{}
		return
	}
	slot.pending = creationTarget{gateway: gateway, groups: deferred}
}

func (t creationTarget) eligible(excluded []netip.Addr) bool {
	if t.gateway == nil {
		return false
	}
	if t.continuation != nil || len(excluded) == 0 {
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

// All listeners on a live gateway share its external port space. The
// resource in holdKey still owns its own unconfirmed writes and leases.
type routerKey struct {
	egress string
	addr   netip.Addr
	ipv4   bool
}

func (key resourceKey) router(addr netip.Addr) routerKey {
	return routerKey{egress: key.endpoint.Egress, addr: addr.Unmap(), ipv4: key.endpoint.Local.Addr().Is4()}
}

func (router routerKey) onRoute(key resourceKey) bool {
	return router == key.router(router.addr)
}

// A write may outlive all demand for the socket. Keep only the exclusion,
// never a lease, a worker, or an entry in the active resource budget.
type creationHolds map[routerKey]routerHolds
type routerHolds map[holdKey]creationHold

// A write constrains its original resource. A conflict also constrains any
// other local listener that would request the same external port on this route.
type holdKey struct {
	resourceKey
	ServicePort
}

func (target holdKey) affects(key resourceKey) bool {
	return (target.ServiceID == "" && target.resourceKey == key) ||
		(target.ExternalPort == key.endpoint.Local.Port() && target.sameTransport(key))
}

func (records routerHolds) blocked(key resourceKey) bool {
	for target := range records {
		if target.ServiceID == "" && target.affects(key) {
			return true
		}
	}
	return false
}

// An uncertain write belongs to its socket allocation. A disputed port
// occupies one slot in every allocation using the same gateway.
func (target holdKey) sharesHistory(key resourceKey) bool {
	return target.ExternalPort != 0 || target.endpoint.Generation == key.endpoint.Generation
}

func (records routerHolds) saturated(key resourceKey) bool {
	if len(records) < DefaultCapacity {
		return false
	}
	count := 0
	for target := range records {
		if target.sharesHistory(key) {
			count++
			if count == DefaultCapacity {
				return true
			}
		}
	}
	return false
}

func (holds creationHolds) prune(now time.Time, retiredThrough uint64) {
	for router, records := range holds {
		for key, hold := range records {
			if (key.ExternalPort == 0 && key.endpoint.Generation <= retiredThrough) ||
				(!hold.expires.IsZero() && !now.Before(hold.expires)) {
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
		if records.saturated(key) || records.blocked(key) {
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

func (holds creationHolds) put(key holdKey, group RouterGroup, hold creationHold) {
	// Another protocol may expose only one address of the original server.
	for _, addr := range group {
		router := key.router(addr)
		if holds[router] == nil {
			holds[router] = make(routerHolds)
		} else if hold.rejectedBy != nil && holds[router].rejected(key.resourceKey, key.ServicePort) {
			continue
		}
		holds[router][key] = hold
	}
}

func (holds creationHolds) record(key resourceKey, group RouterGroup, now time.Time, requested time.Duration, mapping MappingEvidence) (string, time.Duration) {
	hold := mapping.hold(now, requested)
	holds.put(holdKey{resourceKey: key}, group, hold)
	if mapping.Source == expiredGrant {
		return "lease-expired-on-arrival", hold.expires.Sub(now)
	}
	if !hold.expires.IsZero() {
		return "lease-write-unconfirmed", hold.expires.Sub(now)
	}
	if mapping.Source == FailedMappingRollback {
		return "lease-permanent-rollback-failed", 0
	}
	return "lease-permanent-unconfirmed", 0
}

// A late write can expire independently of a conflicting listener. Even a
// finite foreign lease may be renewed, so its duration cannot prove vacancy.
func (holds creationHolds) recordConstraints(key resourceKey, group RouterGroup, now time.Time, requested time.Duration, result LeaseResult) (string, time.Duration) {
	var kind string
	var delay time.Duration
	if result.Outstanding != nil {
		kind, delay = holds.record(key, group, now, requested, *result.Outstanding)
	}
	if conflict := result.DisputedPort; conflict != nil {
		target := holdKey{resourceKey: key, ExternalPort: conflict.ExternalPort}
		holds.put(target, group, creationHold{checkAfter: now.Add(requested), checkAbsent: conflict.CheckAbsent})
		return "lease-port-conflict", max(delay, requested)
	}
	return kind, delay
}

func (a *Authority) operationDue(key resourceKey, r *resource, now time.Time) (creationTarget, []netip.Addr) {
	if r.term != nil {
		if now.Before(r.term.renewal.at) {
			return creationTarget{}, nil
		}
		return creationTarget{gateway: r.term.gateway}, nil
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
	if r.creation.refreshPending {
		r.creation.refresh(a.gateways, r.request)
	}
	for i := range r.creation.slots {
		target := &r.creation.slots[i].pending
		if target.continuation != nil && !now.Before(target.continuation.until) {
			target.continuation = nil
		}
		if target.eligible(excluded) {
			admitted := *target
			admitted.excludedPorts = a.holds[key.router(target.gateway.router)].excludedPorts(key)
			return admitted, excluded
		}
	}
	return creationTarget{}, nil
}

// Partition before the first probe so a slow independent server cannot
// consume a held group later in DHCP order. Ready groups share one deadline.
type creationBatch struct {
	RouterBatch
	deferred []RouterGroup
}

func (b creationBatch) allDeferred() bool {
	return len(b.Groups) == 0 && len(b.deferred) > 0
}

func (t creationTarget) create(ctx context.Context, request Request, excluded []netip.Addr) (LeaseResult, creationBatch) {
	var batch creationBatch
	dynamic, ok := t.gateway.Gateway.(multiRouterGateway)
	if !ok {
		request.ExcludedPorts = t.excludedPorts
		return t.gateway.Create(ctx, request), batch
	}
	groups := t.groups
	if t.continuation != nil {
		groups = t.continuation.Groups
		batch.until = t.continuation.until
		batch.deferred = t.groups
	} else if len(groups) == 0 {
		var err error
		groups, err = dynamic.CreationGroups(request)
		if err != nil {
			return Failed(err), batch
		}
	}
	if len(excluded) == 0 {
		batch.Groups = groups
	} else {
		for _, group := range groups {
			if group.blocked(excluded) {
				batch.deferred = append(batch.deferred, group)
			} else {
				batch.Groups = append(batch.Groups, group)
			}
		}
	}
	if batch.allDeferred() {
		return LeaseResult{}, batch
	}
	return dynamic.CreateOn(ctx, request, batch.RouterBatch), batch
}

// Only the responder waits for recovery. The untried suffix keeps the
// original cutoff and must pass admission again under the new hold.
func (p *creationPlan) deferResponder(result gatewayResult, until time.Time) {
	b := result.batch
	for i, group := range b.Groups {
		if slices.Contains(group, result.Router.Server.Addr()) {
			target := creationTarget{gateway: result.gateway, groups: append(b.deferred, group)}
			if tail := b.Groups[i+1:]; len(tail) > 0 {
				target.continuation = &RouterBatch{Groups: tail, until: until}
			}
			p.slotFor(result.gateway).pending = target
			return
		}
	}
	p.advance(result.gateway, b.deferred)
}

// Static gateways describe their router up front. A discovery client can
// identify it only after an operation has picked a server.
func (result gatewayResult) routers() RouterGroup {
	if len(result.Router.Group) > 0 {
		return result.Router.Group
	}
	return RouterGroup{result.gateway.router}
}

func (result gatewayResult) constrainsCreation() bool {
	return result.Outstanding != nil || result.DisputedPort != nil
}

// Evidence restricts when another write is safe. The operation that failed
// determines which recovery budget to charge, even when no evidence remains.
func (a *Authority) retainConstraints(key resourceKey, result gatewayResult, now time.Time, event *Event) bool {
	if !result.constrainsCreation() || a.closed || key.endpoint.Generation <= a.retiredThrough {
		return false
	}
	if result.Router.Server.IsValid() {
		event.GatewayID = result.Router.Server.String()
	}
	event.Kind, event.CreationHold = a.holds.recordConstraints(key, result.routers(), now, a.config.LeaseTTL, result.LeaseResult)
	return true
}

// Only terminal failures consume a candidate. A canceled read can be retried
// by a surviving owner, but cancellation cannot resolve an uncertain write.
func (a *Authority) finishWithoutLease(key resourceKey, r *resource, result gatewayResult, now time.Time) Event {
	if result.previous != nil {
		return a.failRenewal(key, r, result, now)
	}
	candidate := result.gateway
	constrained := result.constrainsCreation()
	event := Event{Kind: "lease-failed", Endpoint: key.endpoint, Scope: key.scope, Error: result.Err}
	if candidate.router.IsValid() {
		event.GatewayID = candidate.router.String()
	}
	switch {
	case constrained && len(result.Router.Group) > 0:
		r.creation.deferResponder(result, r.operationUntil)
	case !constrained && !result.interrupted:
		r.creation.advance(candidate, result.batch.deferred)
	}
	if result.batch.allDeferred() {
		event.Kind = "lease-creation-deferred"
	}
	if a.retainConstraints(key, result, now, &event) {
		budget := r.groupRecovery(result.routers())
		delay := budget.recordCreationFailure(now)
		if budget.exhausted() {
			event.Kind = recoveryExhaustedEvent
		} else if event.CreationHold > 0 && delay > event.CreationHold {
			event.RetryAfter = delay
		}
	}
	return event
}

// Recheck authorization under the same lock that recorded the write.
func (a *Authority) nextAfterFailure(key resourceKey, r *resource, result gatewayResult, now time.Time) (creationTarget, []netip.Addr) {
	// A lost term with an outstanding write excludes its responder now.
	// Let independent routers run before the next tick can lift a short hold.
	// Without that exclusion, an immediate restart could repeat the same probe.
	if r.term != nil || (!result.constrainsCreation() && (result.previous != nil || result.interrupted)) {
		return creationTarget{}, nil
	}
	if a.closed || key.endpoint.Generation <= a.retiredThrough || !a.needed(key, now, false) {
		return creationTarget{}, nil
	}
	return a.operationDue(key, r, now)
}
