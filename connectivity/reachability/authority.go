package reachability

import (
	"context"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

type resourceKey struct {
	endpoint Endpoint
	scope    Scope
}
type resource struct {
	request        Request
	retired        bool
	creation       creationPlan
	recovery       map[netip.Addr]*mappingRecovery
	graceUntil     time.Time
	restarts       map[string]restartWindow
	term           *leaseTerm
	writeGateway   *gatewayCandidate // Cleared on route loss, even while Delete is in flight.
	operationUntil time.Time
	cancel         context.CancelFunc
}

func (r *resource) key() resourceKey {
	return resourceKey{r.request.Endpoint, r.request.Scope}
}

type Authority struct {
	*gatewayHistory
	maintenance       sync.Mutex
	observation       sync.Mutex
	config            Config
	gateways          []gatewayCandidate
	catalogGeneration uint64
	demands           map[string]Demand
	resources         map[resourceKey]*resource
	changes           chan struct{}
	retiredThrough    uint64
	closed            bool
}

func New(config Config) *Authority {
	return newAuthority(config, &gatewayHistory{
		holds:    make(creationHolds),
		draining: make(map[*resource]RouterGroup),
		writes:   mappingWrites{entries: make(map[mappingIdentity]*mappingEntry)},
	})
}

func newAuthority(config Config, history *gatewayHistory) *Authority {
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Capacity <= 0 || config.Capacity > DefaultCapacity {
		config.Capacity = DefaultCapacity
	}
	if config.DemandTTL <= 0 || config.DemandTTL > DefaultDemandTTL {
		config.DemandTTL = DefaultDemandTTL
	}
	if config.LeaseTTL < time.Second || config.LeaseTTL > DefaultLeaseTTL {
		config.LeaseTTL = DefaultLeaseTTL
	}
	if config.HeadStart <= 0 {
		config.HeadStart = DefaultHeadStart
	}
	if config.Grace <= 0 {
		config.Grace = DefaultGrace
	}
	if config.OperationTimeout <= 0 {
		config.OperationTimeout = DefaultOperationTimeout
	}
	gateways := gatewayCandidates(config.Gateways)
	config.Gateways = nil
	return &Authority{
		config: config, gateways: gateways, gatewayHistory: history,
		demands: make(map[string]Demand), resources: make(map[resourceKey]*resource),
		changes: make(chan struct{}, 1),
	}
}

// Surviving sockets keep their admitted routes and progress. Resolve their
// discovery clients lazily, after any in-flight write has been accounted for.
func (a *Authority) SetGateways(generation uint64, gateways []Gateway) {
	candidates := gatewayCandidates(gateways)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || generation <= a.catalogGeneration {
		return
	}
	a.catalogGeneration = generation
	a.gateways = candidates
	for _, r := range a.resources {
		if r.term == nil && r.creation.hasDiscovery() {
			r.creation.refreshPending = true
		}
	}
}

func (a *Authority) Changes() <-chan struct{}        { return a.changes }
func (a *Authority) Grace() time.Duration            { return a.config.Grace }
func (a *Authority) OperationTimeout() time.Duration { return a.config.OperationTimeout }
func (a *Authority) signal() {
	select {
	case a.changes <- struct{}{}:
	default:
	}
}
func (a *Authority) emit(event Event) {
	if a.config.Observe != nil {
		a.observation.Lock()
		defer a.observation.Unlock()
		a.config.Observe(event)
	}
}
func (a *Authority) SetDemand(d Demand) error {
	now := a.config.Now()
	if d.ID == "" || !validEndpoint(d.Endpoint) || !d.Until.After(now) || !d.Content || (d.Scope.Remote.IsValid() && d.Scope.Remote.Port() == 0) {
		return ErrInvalid
	}
	if d.Until.After(now.Add(a.config.DemandTTL)) {
		d.Until = now.Add(a.config.DemandTTL)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ErrClosed
	}
	if d.Endpoint.Generation <= a.retiredThrough {
		return ErrInvalid
	}
	prev, hadPrev := a.demands[d.ID]
	if !hadPrev && len(a.demands) >= a.config.Capacity {
		return ErrCapacity
	}
	a.demands[d.ID] = d
	nextKey := resourceKey{d.Endpoint, d.Scope}
	a.syncResourceGraceLocked(nextKey, now)
	if hadPrev {
		prevKey := resourceKey{prev.Endpoint, prev.Scope}
		if prevKey != nextKey {
			a.syncResourceGraceLocked(prevKey, now)
		}
	}
	a.cancelUnneeded(now)
	a.signal()
	return nil
}
func (a *Authority) Withdraw(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.config.Now()
	if prev, exists := a.demands[id]; exists {
		delete(a.demands, id)
		a.syncResourceGraceLocked(resourceKey{prev.Endpoint, prev.Scope}, now)
	}
	a.cancelUnneeded(now)
	a.signal()
}
func (a *Authority) Retire(generation uint64) {
	a.RetireSockets(generation, nil)
}
func (a *Authority) retireLocked(generation uint64) {
	if generation > a.retiredThrough {
		a.retiredThrough = generation
	}
	a.retainBindingsLocked(func(key resourceKey) bool { return key.endpoint.Generation > generation })
	a.signal()
}
func (a *Authority) needed(key resourceKey, now time.Time, existing bool) bool {
	return a.demandUntil(key, now, existing).After(now)
}
func (a *Authority) demandUntil(key resourceKey, now time.Time, existing bool) time.Time {
	var until time.Time
	for _, d := range a.demands {
		if d.Endpoint == key.endpoint && d.Scope == key.scope && d.Until.After(now) && (!d.Direct || (existing && d.RetainLease)) && d.Until.After(until) {
			until = d.Until
		}
	}
	return until
}

// Start the grace window as soon as a resource loses its last active demand
// and clear it if demand returns, so a single delayed cleanup pass after Grace
// revokes unneeded leases without requiring an intervening Reconcile pass.
func (a *Authority) syncResourceGraceLocked(key resourceKey, now time.Time) {
	r := a.resources[key]
	if r == nil {
		return
	}
	if a.needed(key, now, r.term != nil) {
		r.graceUntil = time.Time{}
		return
	}
	if !a.closed && key.endpoint.Generation > a.retiredThrough && r.graceUntil.IsZero() {
		r.graceUntil = now.Add(a.config.Grace)
	}
}
func (a *Authority) cancelUnneeded(now time.Time) {
	for key, r := range a.resources {
		if r.cancel != nil && a.demandUntil(key, now, r.term != nil).Before(r.operationUntil) {
			r.cancel()
		}
	}
}
func (a *Authority) currentBinding(key resourceKey, r *resource) bool {
	return !a.closed && r != nil && !r.retired && key.endpoint.Generation > a.retiredThrough
}

// ICE can select an already signaled mapping during idle grace. Look up
// only the caller's bound ports, without making idle grants publishable.
func (a *Authority) MappingsForSelection(endpoints []Endpoint) []Fact {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.config.Now()
	var facts []Fact
	for _, endpoint := range endpoints {
		key := resourceKey{endpoint: endpoint}
		r := a.resources[key]
		if !a.currentBinding(key, r) || !r.term.current(now) {
			continue
		}
		if now.Before(r.graceUntil) || a.needed(key, now, true) {
			facts = append(facts, r.term.fact(key))
		}
	}
	return facts
}

func (a *Authority) Facts() []Fact {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.config.Now()
	facts := make([]Fact, 0, len(a.resources))
	for key, r := range a.resources {
		if !a.currentBinding(key, r) || !a.needed(key, now, true) {
			continue
		}
		if key.endpoint.Local.Addr().Is6() && PublicAddress(key.endpoint.Local.Addr()) {
			facts = append(facts, Fact{Endpoint: key.endpoint, Scope: key.scope, External: key.endpoint.Local, Kind: "native-ipv6"})
		}
		if r.term.current(now) {
			facts = append(facts, r.term.fact(key))
		}
	}
	return facts
}

// Fast local failures (e.g. ICMP unreachable or immediate refusal) can advance
// through one protocol chain without waiting on a slow sibling, while slow
// timeouts yield after one step so new demands and renewals stay bounded near
// OperationTimeout.
const (
	maxStepsPerPass     = 3
	fastFallbackDivisor = 4
)

type stepOutcome uint8

const (
	stepDone stepOutcome = iota
	// stepContinue permits another fast fallback step within the same pass.
	stepContinue
	// stepYieldFallback reports FallbackPending so a rewound plan runs on the
	// next pass rather than looping again inside the current pass.
	stepYieldFallback
)

// Reconcile runs independent resources concurrently. Each step rechecks
// demand and deadlines. Serialized passes preserve single-flight.
//
// When onLeaseReady is non-nil, it is invoked outside the state lock as soon as
// a lease is created or changes its external endpoint, without waiting for
// slower sibling gateways in the same pass. Because resources reconcile
// concurrently before Reconcile releases its pass serialization, onLeaseReady
// may be called concurrently across resources; callers must make it
// concurrency-safe and must not reenter Reconcile or Close.
func (a *Authority) Reconcile(ctx context.Context, onLeaseReady func(Fact)) ReconcileResult {
	a.maintenance.Lock()
	defer a.maintenance.Unlock()
	a.mu.Lock()
	now := a.config.Now()
	if !a.closed {
		a.holds.prune(now)
	}
	for id, d := range a.demands {
		if !d.Until.After(now) {
			delete(a.demands, id)
		}
	}
	for _, d := range a.demands {
		key := resourceKey{d.Endpoint, d.Scope}
		if !d.Direct && a.resources[key] == nil && len(a.resources) < a.config.Capacity {
			req := Request{Endpoint: d.Endpoint, Scope: d.Scope, Lifetime: a.config.LeaseTTL}
			a.resources[key] = &resource{
				request:  req,
				creation: newCreationPlan(now.Add(a.config.HeadStart), a.gateways, req),
			}
		}
	}
	keys := make([]resourceKey, 0, len(a.resources))
	for key := range a.resources {
		keys = append(keys, key)
	}
	a.mu.Unlock()
	fastBudget := a.config.OperationTimeout / fastFallbackDivisor
	var fallbackPending atomic.Bool
	var history historyPass
	var workers sync.WaitGroup
	for _, key := range keys {
		workers.Go(func() {
			for step := range maxStepsPerPass {
				if step > 0 && a.config.Now().Sub(now) >= fastBudget {
					fallbackPending.Store(true)
					return
				}
				switch a.reconcileResource(ctx, key, onLeaseReady, &history) {
				case stepDone:
					return
				case stepYieldFallback:
					fallbackPending.Store(true)
					return
				case stepContinue:
				}
			}
			fallbackPending.Store(true)
		})
	}
	workers.Wait()
	return ReconcileResult{FallbackPending: fallbackPending.Load()}
}

func (a *Authority) reconcileResource(ctx context.Context, key resourceKey, onLeaseReady func(Fact), history *historyPass) stepOutcome {
	a.mu.Lock()
	r := a.resources[key]
	now := a.config.Now()
	if !r.retired && r.term != nil && !r.term.canRenew(now) {
		// Expiry retires the handle, not the last possible write. Reopen
		// independent candidates under the same exclusions as creation.
		event := a.expireRenewal(key, r, now, nil)
		a.mu.Unlock()
		a.signal()
		a.emit(event)
		a.mu.Lock()
		now = a.config.Now()
	}
	needed := !a.closed && a.needed(key, now, r.term != nil)
	if r.retired || !needed {
		if r.graceUntil.IsZero() {
			r.graceUntil = now.Add(a.config.Grace)
		}
		if !r.retired && now.Before(r.graceUntil) && !a.closed && key.endpoint.Generation > a.retiredThrough {
			a.mu.Unlock()
			return stepDone
		}
		a.releaseLocked(ctx, key, r, r.term)
		if needed {
			return stepYieldFallback
		}
		return stepDone
	}
	r.graceUntil = time.Time{}
	if ctx.Err() != nil {
		a.mu.Unlock()
		return stepDone
	}
	target, excluded := a.operationDue(key, r, now)
	var check mappingRead
	if target.gateway == nil {
		// A readback must never displace a renewal or an independent fallback.
		check = a.nextCheck(key, r, now, history)
		if check.read == nil {
			a.mu.Unlock()
			return stepDone
		}
	}
	r.operationUntil = minTime(a.demandUntil(key, now, r.term != nil), now.Add(a.config.OperationTimeout))
	// A later maintenance pass may have a different parent. Preserve the
	// original caller's cutoff in the authority clock's time domain.
	if deadline, ok := ctx.Deadline(); ok {
		r.operationUntil = minTime(r.operationUntil, now.Add(time.Until(deadline)))
	}
	if target.continuation != nil {
		r.operationUntil = minTime(r.operationUntil, target.continuation.until)
	}
	if r.term != nil && r.term.lease.Renewal == RenewWithinTerm {
		// A delayed retry must not start using an expired handle.
		r.operationUntil = minTime(r.operationUntil, r.term.expires)
	}
	// Translate the injectable authority clock to a duration. This bounds the
	// real operation even when tests use a clock with a different wall epoch.
	budget := r.operationUntil.Sub(now)
	operation, cancel := context.WithTimeout(ctx, budget)
	// A vacancy read cannot leave a pending write on the last failed gateway.
	r.cancel, r.writeGateway = cancel, target.gateway
	a.mu.Unlock()
	defer cancel()
	if check.read != nil {
		if check.purpose == checkCapacity {
			a.emit(Event{Kind: "lease-capacity-check", Endpoint: key.endpoint, Scope: key.scope, GatewayID: check.router.addr.String()})
		}
		absent, err := check.read(operation)
		if a.finishMappingCheck(key, r, check, absent, err) {
			return stepYieldFallback
		}
		return stepDone
	}

	outcome := a.runGatewayWindow(operation, key, r, target, excluded, onLeaseReady)
	if ctx.Err() != nil {
		return stepDone
	}
	return outcome
}

// Caller holds a.mu. Settle the grant against the observed network and
// server epoch before a waiting delete can decide who owns the mapping.
func (a *Authority) settleWriteLocked(key resourceKey, r *resource, result *gatewayResult, claim *mappingClaim, now time.Time) (*leaseTerm, bool) {
	if r.writeGateway != result.gateway {
		// A late reply must never repopulate evidence on a replacement link.
		result.Outstanding = nil
		result.RejectedPorts = nil
		result.DisputedPort = nil
	}
	// A late grant still needs an owner for cleanup. Its epoch and ICE
	// identity cannot authorize changes to the surviving bindings.
	if !r.retired && !a.acceptGatewayEpoch(key, r, *result, now) {
		claim.finish(nil)
		return nil, false
	}
	var term *leaseTerm
	if result.Status == LeaseGranted {
		term = result.confirmedTerm(now)
		if !r.retired {
			term.grant = r.creation.grantFor(result, now)
		}
	}
	claim.finish(term)
	return term, true
}

func (a *Authority) runGatewayWindow(ctx context.Context, key resourceKey, r *resource, target creationTarget, excluded []netip.Addr, onLeaseReady func(Fact)) stepOutcome {
	for {
		claim := a.writes.forEndpoint(target.gateway, key.endpoint)
		if err := claim.begin(ctx, r.term); err != nil {
			a.mu.Lock()
			r.cancel = nil
			a.mu.Unlock()
			return stepDone
		}
		result := a.tryGateway(ctx, r, target, excluded)
		a.mu.Lock()
		now := a.config.Now()
		term, accepted := a.settleWriteLocked(key, r, &result, claim, now)
		switch {
		case !accepted:
			r.cancel = nil
			a.mu.Unlock()
			a.signal()
			a.emit(Event{Kind: "lease-superseded", Endpoint: key.endpoint, Scope: key.scope, GatewayID: result.Lease.GatewayID})
			return stepDone
		case r.retired:
			a.releaseAfterWriteLocked(ctx, key, r, result, term, now)
			return stepDone
		case term != nil:
			switch {
			case a.closed || key.endpoint.Generation <= a.retiredThrough || !a.needed(key, now, result.previous != nil):
				a.releaseLocked(ctx, key, r, term)
				return stepDone
			case term.live(now):
				announce := !result.previous.live(now) || term.lease.External != result.previous.lease.External
				r.install(term)
				fact := term.fact(key)
				a.mu.Unlock()
				if onLeaseReady != nil && announce {
					onLeaseReady(fact)
				}
				a.emit(Event{
					Kind: "lease-ready", Endpoint: key.endpoint, Scope: key.scope, GatewayID: fact.GatewayID,
					ServerEpoch: result.Lease.GrantEpoch, ServerRestarted: result.Restart != nil,
				})
				a.signal()
				return stepDone
			default:
				term.claim.forget()
				result.LeaseResult = result.expiredGrantResult()
			}
		}

		refreshing := r.creation.refreshPending
		event := a.finishWithoutLease(key, r, result, now)
		lost := result.previous != nil && r.term == nil
		target, excluded = a.nextAfterFailure(key, r, result, now)
		// Only the untried tail can share this deadline. A new gateway
		// must recheck demand and the remaining fast fallback budget.
		resume := target.gateway == result.gateway && target.continuation != nil && ctx.Err() == nil
		if !resume {
			r.cancel = nil
		}
		a.mu.Unlock()

		a.reportGatewayFailure(key, result, event, lost, resume)
		if !resume {
			if target.gateway == nil {
				return stepDone
			}
			// A new probe window needs fresh admission even when the prior
			// failure was immediate.
			if refreshing || result.previous != nil || result.constrainsCreation() || result.interrupted {
				return stepYieldFallback
			}
			return stepContinue
		}
	}
}

func (a *Authority) reportGatewayFailure(key resourceKey, result gatewayResult, event Event, lost, resume bool) {
	if restart := result.Restart; restart != nil {
		event.GatewayID = restart.GatewayID
		event.ServerRestarted = true
		event.ServerEpoch = restart.ObservedEpoch
	}
	if !resume && result.previous == nil && !result.batch.allDeferred() {
		a.emit(Event{Kind: "gateway-unavailable", Endpoint: key.endpoint, Scope: key.scope, Error: result.Err})
	}
	if lost || result.Restart != nil {
		a.signal()
	}
	if lost {
		a.emit(Event{Kind: "lease-lost", Endpoint: key.endpoint, Scope: key.scope, GatewayID: result.previous.lease.GatewayID, Error: result.Err})
	}
	a.emit(event)
}

func (a *Authority) tryGateway(operation context.Context, r *resource, target creationTarget, excluded []netip.Addr) gatewayResult {
	gateway := target.gateway
	result := gatewayResult{gateway: gateway, previous: r.term, issued: a.config.Now()}
	// If dispatch misses the deadline, only the untried suffix expires.
	// Groups already deferred by an earlier write keep their recovery slot.
	result.batch.deferred = target.groups
	switch {
	case operation.Err() != nil:
		result.LeaseResult = Failed(operation.Err())
	case !result.issued.Before(r.operationUntil) || gateway.Gateway == nil:
		result.LeaseResult = Failed(ErrUnavailable)
	case result.previous != nil:
		result.LeaseResult = gateway.Renew(operation, r.request, result.previous.lease)
	default:
		result.LeaseResult, result.batch = target.create(operation, r.request, excluded)
		if len(result.RejectedPorts) > 0 {
			a.mu.Lock()
			if !r.retired && r.writeGateway == gateway {
				a.retainRejections(r.key(), result, a.config.Now())
			}
			a.mu.Unlock()
			for _, rejected := range result.RejectedPorts {
				a.emit(Event{Kind: "lease-port-rejected", Endpoint: r.request.Endpoint, Scope: r.request.Scope,
					GatewayID: gateway.router.String(), ExternalPort: rejected.ExternalPort})
			}
		}
	}
	// A diagnostic from a nested operation cannot cancel this attempt or
	// erase evidence of a write.
	result.interrupted = operation.Err() == context.Canceled
	if result.Status == LeaseGranted && !validLease(result.Lease, a.config.LeaseTTL) {
		// An invalid grant can still identify the server whose term failed.
		rollback := RollbackInvalidGrant(operation, gateway, r.request, result.Lease, a.config.OperationTimeout)
		rollback.Router = result.Router
		rollback.Restart = result.Restart
		result.LeaseResult = rollback
	}
	return result
}

func minTime(first, second time.Time) time.Time {
	if first.Before(second) {
		return first
	}
	return second
}
func validLease(lease Lease, limit time.Duration) bool {
	return lease.External.IsValid() && lease.External.Port() != 0 && PublicAddress(lease.External.Addr()) && lease.Lifetime > 0 && lease.Lifetime <= limit && lease.GatewayID != "" && lease.ResourceID != ""
}
func (a *Authority) Close(ctx context.Context) {
	a.mu.Lock()
	if !a.closed {
		a.stopLocked()
		a.retainGatewaysLocked(nil)
	}
	a.mu.Unlock()
	a.Reconcile(ctx, nil)
}

func (a *Authority) stopLocked() {
	a.closed = true
	a.retainBindingsLocked(func(resourceKey) bool { return false })
}

type gatewayResult struct {
	LeaseResult
	interrupted bool
	batch       creationBatch
	gateway     *gatewayCandidate
	previous    *leaseTerm
	issued      time.Time
}

func (r *resource) install(term *leaseTerm) {
	if len(r.recovery) != 0 {
		if r.term == nil {
			r.restoreCreation(term.mapping.routers)
		} else {
			r.restoreRecovery(term.mapping.routers)
		}
	}
	r.term = term
	r.cancel = nil
	r.creation.refreshPending = false
}

func (term *leaseTerm) current(now time.Time) bool {
	return term.live(now) && term.claim.current()
}

func (term *leaseTerm) fact(key resourceKey) Fact {
	return Fact{
		Endpoint: key.endpoint, Scope: key.scope, grant: term.grant, External: term.lease.External,
		ExpiresAt: term.expires, Kind: term.lease.Kind, GatewayID: term.lease.GatewayID,
	}
}
