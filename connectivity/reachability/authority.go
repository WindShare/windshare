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
	creation       creationPlan
	recovery       map[netip.Addr]*mappingRecovery
	graceUntil     time.Time
	refreshPending bool
	restarts       map[string]ServerRestart
	term           *leaseTerm
	operationUntil time.Time
	cancel         context.CancelFunc
}
type Authority struct {
	mu             sync.Mutex
	maintenance    sync.Mutex
	observation    sync.Mutex
	config         Config
	gateways       []gatewayCandidate
	holds          creationHolds
	demands        map[string]Demand
	resources      map[resourceKey]*resource
	changes        chan struct{}
	retiredThrough uint64
	closed         bool
}

func New(config Config) *Authority {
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
	if len(config.Gateways) > DefaultCapacity {
		config.Gateways = config.Gateways[:DefaultCapacity]
	}
	gateways := gatewayCandidates(config.Gateways)
	config.Gateways = nil
	return &Authority{
		config: config, gateways: gateways, holds: make(creationHolds),
		demands: make(map[string]Demand), resources: make(map[resourceKey]*resource),
		changes: make(chan struct{}, 1),
	}
}
func (a *Authority) Changes() <-chan struct{} { return a.changes }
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
	if _, exists := a.demands[d.ID]; !exists && len(a.demands) >= a.config.Capacity {
		return ErrCapacity
	}
	a.demands[d.ID] = d
	a.cancelUnneeded(now)
	a.signal()
	return nil
}
func (a *Authority) Withdraw(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.demands, id)
	a.cancelUnneeded(a.config.Now())
	a.signal()
}
func (a *Authority) Retire(generation uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if generation > a.retiredThrough {
		a.retiredThrough = generation
	}
	for id, d := range a.demands {
		if d.Endpoint.Generation <= generation {
			delete(a.demands, id)
		}
	}
	a.cancelUnneeded(a.config.Now())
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
func (a *Authority) cancelUnneeded(now time.Time) {
	for key, r := range a.resources {
		if r.cancel != nil && a.demandUntil(key, now, r.term != nil).Before(r.operationUntil) {
			r.cancel()
		}
	}
}
func (a *Authority) Facts() []Fact {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.config.Now()
	facts := make([]Fact, 0, len(a.resources))
	for key, r := range a.resources {
		if key.endpoint.Generation <= a.retiredThrough || !a.needed(key, now, true) {
			continue
		}
		if key.endpoint.Local.Addr().Is6() && PublicAddress(key.endpoint.Local.Addr()) {
			facts = append(facts, Fact{Endpoint: key.endpoint, Scope: key.scope, External: key.endpoint.Local, Kind: "native-ipv6"})
		}
		if r.term.live(now) {
			facts = append(facts, r.term.fact(key))
		}
	}
	return facts
}

// Reconcile is invoked by the connectivity owner's background maintenance
// worker. Each resource owns one gateway window per pass, including the
// independent servers remaining after a failed rollback. Joining workers
// between windows keeps capacity bounded and operations single-flight.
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
	a.holds.prune(now, a.retiredThrough)
	for id, d := range a.demands {
		if !d.Until.After(now) {
			delete(a.demands, id)
		}
	}
	for _, d := range a.demands {
		key := resourceKey{d.Endpoint, d.Scope}
		if !d.Direct && a.resources[key] == nil && len(a.resources) < a.config.Capacity {
			a.resources[key] = &resource{
				request:  Request{Endpoint: d.Endpoint, Scope: d.Scope, Lifetime: a.config.LeaseTTL},
				creation: newCreationPlan(now.Add(a.config.HeadStart), a.gateways),
			}
		}
	}
	keys := make([]resourceKey, 0, len(a.resources))
	for key := range a.resources {
		keys = append(keys, key)
	}
	a.mu.Unlock()
	var fallbackPending atomic.Bool
	var history historyPass
	var workers sync.WaitGroup
	for _, key := range keys {
		workers.Go(func() {
			if a.reconcileResource(ctx, key, onLeaseReady, &history) {
				fallbackPending.Store(true)
			}
		})
	}
	workers.Wait()
	return ReconcileResult{FallbackPending: fallbackPending.Load()}
}

func (a *Authority) reconcileResource(ctx context.Context, key resourceKey, onLeaseReady func(Fact), history *historyPass) bool {
	a.mu.Lock()
	r := a.resources[key]
	now := a.config.Now()
	if r.term != nil && !r.term.canRenew(now) {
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
	if !needed {
		if r.graceUntil.IsZero() {
			r.graceUntil = now.Add(a.config.Grace)
		}
		if now.Before(r.graceUntil) && !a.closed && key.endpoint.Generation > a.retiredThrough {
			a.mu.Unlock()
			return false
		}
		delete(a.resources, key)
		a.mu.Unlock()
		if r.term != nil {
			a.releaseLease(ctx, key, r)
		}
		return false
	}
	r.graceUntil = time.Time{}
	if ctx.Err() != nil {
		a.mu.Unlock()
		return false
	}
	target, excluded := a.operationDue(key, r, now)
	var check mappingRead
	if target.gateway == nil {
		// A readback must never displace a renewal or an independent fallback.
		check = a.nextCheck(key, r, now, history)
		if check.read == nil {
			a.mu.Unlock()
			return false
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
	r.cancel = cancel
	a.mu.Unlock()
	defer cancel()
	if check.read != nil {
		if check.purpose == checkCapacity {
			a.emit(Event{Kind: "lease-capacity-check", Endpoint: key.endpoint, Scope: key.scope, GatewayID: check.router.addr.String()})
		}
		absent, err := check.read(operation)
		return a.finishMappingCheck(key, r, check, absent, err)
	}

	return a.runGatewayWindow(operation, key, r, target, excluded, onLeaseReady) && ctx.Err() == nil
}

func (a *Authority) runGatewayWindow(ctx context.Context, key resourceKey, r *resource, target creationTarget, excluded []netip.Addr, onLeaseReady func(Fact)) bool {
	for {
		result := a.tryGateway(ctx, r, target, excluded)
		a.mu.Lock()
		now := a.config.Now()
		if result.Status == LeaseGranted {
			term := a.confirmGrant(key, r, result, now)
			switch {
			case term == nil:
				r.cancel = nil
				a.mu.Unlock()
				a.signal()
				a.emit(Event{Kind: "lease-superseded", Endpoint: key.endpoint, Scope: key.scope, GatewayID: result.Lease.GatewayID})
				return false
			case a.closed || key.endpoint.Generation <= a.retiredThrough || !a.needed(key, now, result.previous != nil):
				delete(a.resources, key)
				r.term = term
				a.mu.Unlock()
				a.releaseLease(ctx, key, r)
				return false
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
					ServerEpoch: result.Lease.GrantEpoch, ServerRestarted: result.Lease.Restart != nil,
				})
				a.signal()
				return false
			default:
				result.LeaseResult = result.expiredGrantResult()
			}
		}

		event := a.finishWithoutLease(key, r, result, now)
		lost := result.previous != nil && r.term == nil
		target, excluded = a.nextAfterFailure(key, r, result, now)
		// Only the untried tail of this window can run inline. A new gateway
		// or a recovered group gets a separate budget on the next pass.
		resume := target.gateway == result.gateway && target.continuation != nil && ctx.Err() == nil
		r.restarts = nil
		if !resume {
			r.cancel = nil
		}
		a.mu.Unlock()

		if !resume && result.previous == nil && !result.batch.allDeferred() {
			a.emit(Event{Kind: "gateway-unavailable", Endpoint: key.endpoint, Scope: key.scope, Error: result.Err})
		}
		if lost {
			a.signal()
			a.emit(Event{Kind: "lease-lost", Endpoint: key.endpoint, Scope: key.scope, GatewayID: result.previous.lease.GatewayID, Error: result.Err})
		}
		a.emit(event)
		if !resume {
			return target.gateway != nil
		}
	}
}

func (a *Authority) tryGateway(operation context.Context, r *resource, target creationTarget, excluded []netip.Addr) gatewayResult {
	gateway := target.gateway
	result := gatewayResult{gateway: gateway, previous: r.term, issued: a.config.Now()}
	// If dispatch misses the deadline, only the untried suffix expires.
	// Groups already deferred by an earlier write keep their recovery slot.
	result.batch.deferred = target.deferred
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
			a.retainRejections(resourceKey{r.request.Endpoint, r.request.Scope}, result, a.config.Now())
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
	a.closed = true
	clear(a.demands)
	clear(a.holds)
	a.cancelUnneeded(a.config.Now())
	a.mu.Unlock()
	a.Reconcile(ctx, nil)
}

type gatewayResult struct {
	LeaseResult
	interrupted bool
	batch       creationBatch
	gateway     *gatewayCandidate
	previous    *leaseTerm
	issued      time.Time
}

// Caller holds a.mu. A grant can establish a restart even when it reaches
// us too late to publish. Only a superseded epoch invalidates the write itself.
func (a *Authority) confirmGrant(key resourceKey, r *resource, result gatewayResult, now time.Time) *leaseTerm {
	lease := result.Lease
	restart, observed := r.restarts[lease.GatewayID]
	r.restarts = nil
	if observed && lease.Restart == nil && restart.supersedes(lease.GrantEpoch) {
		if r.term != nil {
			r.term.renewal.at = now
		}
		return nil
	}
	if lease.Restart != nil {
		a.invalidateRestartedLeases(key, r, lease.GatewayID, *lease.Restart, now)
	}
	return result.confirmedTerm(now)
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
	r.refreshPending = false
}

func (term *leaseTerm) fact(key resourceKey) Fact {
	return Fact{
		Endpoint: key.endpoint, Scope: key.scope, External: term.lease.External,
		ExpiresAt: term.expires, Kind: term.lease.Kind, GatewayID: term.lease.GatewayID,
	}
}

// Grants through the last confirmed reading can belong to the new epoch,
// including those installed while a sibling was confirming its address.
func (restart ServerRestart) supersedes(grantEpoch uint32) bool {
	return grantEpoch > restart.ObservedEpoch
}

// Caller holds a.mu so sibling replies cannot publish an obsolete server epoch.
func (a *Authority) invalidateRestartedLeases(key resourceKey, r *resource, gatewayID string, restart ServerRestart, now time.Time) {
	for otherKey, other := range a.resources {
		if other == r || otherKey.endpoint.Egress != key.endpoint.Egress {
			continue
		}
		if other.cancel != nil {
			if other.restarts == nil {
				other.restarts = make(map[string]ServerRestart)
			}
			other.restarts[gatewayID] = restart
		}
		if term := other.term; term != nil && term.lease.GatewayID == gatewayID && restart.supersedes(term.lease.GrantEpoch) {
			term.invalidate(now)
		}
	}
}
