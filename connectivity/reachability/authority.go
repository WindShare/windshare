package reachability

import (
	"context"
	"errors"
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
	restarts       map[string]uint32
	gateway        *gatewayCandidate
	lease          Lease
	term           leaseTerm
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
		if r.cancel != nil && a.demandUntil(key, now, r.gateway != nil).Before(r.operationUntil) {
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
		if r.gateway != nil && now.Before(r.term.expires) {
			facts = append(facts, Fact{Endpoint: key.endpoint, Scope: key.scope, External: r.lease.External, ExpiresAt: r.term.expires, Kind: r.lease.Kind, GatewayID: r.lease.GatewayID})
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
	if r.term.unconfirmedExpired(now) {
		// Expiry retires the handle, not the last possible write. Reopen
		// independent candidates under the same exclusions as creation.
		event := a.expireRenewal(key, r, now)
		a.mu.Unlock()
		a.signal()
		a.emit(event)
		a.mu.Lock()
		now = a.config.Now()
	}
	needed := !a.closed && a.needed(key, now, r.gateway != nil)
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
		if r.gateway != nil {
			a.deleteLease(ctx, r)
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
	r.operationUntil = minTime(a.demandUntil(key, now, r.gateway != nil), now.Add(a.config.OperationTimeout))
	// A later maintenance pass may have a different parent. Preserve the
	// original caller's cutoff in the authority clock's time domain.
	if deadline, ok := ctx.Deadline(); ok {
		r.operationUntil = minTime(r.operationUntil, now.Add(time.Until(deadline)))
	}
	if target.continuation != nil {
		r.operationUntil = minTime(r.operationUntil, target.continuation.until)
	}
	if r.term.pending != nil {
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
		if result.Status == LeaseGranted {
			a.finishGrant(ctx, key, r, result, onLeaseReady)
			return false
		}

		a.mu.Lock()
		now := a.config.Now()
		event := a.finishWithoutLease(key, r, result, now)
		lost := result.oldGateway != nil && r.gateway == nil
		target, excluded = a.nextAfterFailure(key, r, result, now)
		// Only the untried tail of this window can run inline. A new gateway
		// or a recovered group gets a separate budget on the next pass.
		resume := target.gateway == result.gateway && target.continuation != nil && ctx.Err() == nil
		r.restarts = nil
		if !resume {
			r.cancel = nil
		}
		a.mu.Unlock()

		if !resume && result.oldGateway == nil && !result.batch.allDeferred() {
			a.emit(Event{Kind: "gateway-unavailable", Endpoint: key.endpoint, Scope: key.scope, Error: result.Err})
		}
		if lost {
			a.signal()
			a.emit(Event{Kind: "lease-lost", Endpoint: key.endpoint, Scope: key.scope, GatewayID: result.oldLease.GatewayID, Error: result.Err})
		}
		a.emit(event)
		if !resume {
			return target.gateway != nil
		}
	}
}

func (a *Authority) tryGateway(operation context.Context, r *resource, target creationTarget, excluded []netip.Addr) gatewayResult {
	gateway := target.gateway
	result := gatewayResult{gateway: gateway, oldGateway: r.gateway, oldLease: r.lease, issued: a.config.Now()}
	// If dispatch misses the deadline, only the untried suffix expires.
	// Groups already deferred by an earlier write keep their recovery slot.
	result.batch.deferred = target.deferred
	switch {
	case operation.Err() != nil:
		result.LeaseResult = Failed(operation.Err())
	case !result.issued.Before(r.operationUntil) || gateway.Gateway == nil:
		result.LeaseResult = Failed(ErrUnavailable)
	case result.oldGateway != nil:
		result.LeaseResult = gateway.Renew(operation, r.request, result.oldLease)
	default:
		result.LeaseResult, result.batch = target.create(operation, r.request, excluded)
	}
	// A diagnostic from a nested operation cannot cancel this attempt or
	// erase evidence of a write.
	result.interrupted = operation.Err() == context.Canceled
	if result.Status == LeaseGranted && !validLease(result.Lease, a.config.LeaseTTL) {
		a.deleteLease(operation, &resource{request: r.request, gateway: gateway, lease: result.Lease})
		// An invalid grant can still identify the server whose term failed.
		lost := Lost(errors.Join(ErrInvalidResponse, ErrLeaseLost))
		lost.Router = result.Router
		result.LeaseResult = lost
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
func (a *Authority) deleteLease(ctx context.Context, r *resource) {
	// Revocation has independent bounded ownership after demand or work expiry.
	operation, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.config.OperationTimeout)
	defer cancel()
	err := r.gateway.Delete(operation, r.request, r.lease)
	if err != nil && r.term.pending != nil {
		// Demand may end before expiry. A failed revocation cannot free
		// the same port for a later owner while a renewal may survive.
		a.mu.Lock()
		a.preserveRenewal(resourceKey{r.request.Endpoint, r.request.Scope}, r, a.config.Now())
		a.mu.Unlock()
	}
	a.emit(Event{Kind: "lease-revoked", Endpoint: r.request.Endpoint, Scope: r.request.Scope, GatewayID: r.lease.GatewayID, Error: err})
	a.signal()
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
	oldGateway  *gatewayCandidate
	oldLease    Lease
	issued      time.Time
}

func (a *Authority) finishGrant(ctx context.Context, key resourceKey, r *resource, result gatewayResult, onLeaseReady func(Fact)) {
	gateway, oldGateway, oldLease := result.gateway, result.oldGateway, result.oldLease
	lease, issued := result.Lease, result.issued
	a.mu.Lock()
	r.cancel = nil
	now := a.config.Now()
	// A reply already in flight at a sibling's restart must not resurrect the
	// old server epoch after that sibling invalidated published authority.
	if epoch, restarted := r.restarts[lease.GatewayID]; restarted && lease.ServerEpoch > epoch && !lease.ServerRestarted {
		r.restarts = nil
		r.term.renewAt = now
		a.mu.Unlock()
		a.signal()
		a.emit(Event{Kind: "lease-superseded", Endpoint: key.endpoint, Scope: key.scope, GatewayID: lease.GatewayID})
		return
	}
	r.restarts = nil
	stillNeeded := !a.closed && a.needed(key, now, oldGateway != nil) && key.endpoint.Generation > a.retiredThrough
	if lease.ServerRestarted {
		a.invalidateRestartedLeases(key, r, lease, now)
	}
	if len(r.recovery) != 0 {
		if oldGateway == nil {
			r.restoreCreation(result.routers())
		} else {
			r.restoreRecovery(result.routers())
		}
	}
	r.refreshPending = false
	r.gateway = gateway
	r.lease = lease
	r.term = confirmedTerm(issued, lease.Lifetime)
	stillNeeded = stillNeeded && now.Before(r.term.expires)
	if !stillNeeded {
		delete(a.resources, key)
	}
	fact := Fact{
		Endpoint:  key.endpoint,
		Scope:     key.scope,
		External:  lease.External,
		ExpiresAt: r.term.expires,
		Kind:      lease.Kind,
		GatewayID: lease.GatewayID,
	}
	a.mu.Unlock()
	if !stillNeeded {
		a.deleteLease(ctx, r)
		return
	}
	if onLeaseReady != nil && (oldGateway == nil || lease.External != oldLease.External) {
		onLeaseReady(fact)
	}
	a.emit(Event{Kind: "lease-ready", Endpoint: key.endpoint, Scope: key.scope, GatewayID: lease.GatewayID, ServerEpoch: lease.ServerEpoch, ServerRestarted: lease.ServerRestarted})
	a.signal()
}

// Caller holds a.mu so sibling replies cannot publish an obsolete server epoch.
func (a *Authority) invalidateRestartedLeases(key resourceKey, r *resource, lease Lease, now time.Time) {
	for otherKey, other := range a.resources {
		if other == r || otherKey.endpoint.Egress != key.endpoint.Egress {
			continue
		}
		if other.cancel != nil {
			if other.restarts == nil {
				other.restarts = make(map[string]uint32)
			}
			other.restarts[lease.GatewayID] = lease.ServerEpoch
		}
		if other.lease.GatewayID == lease.GatewayID && other.lease.ServerEpoch > lease.ServerEpoch {
			other.term = leaseTerm{expires: now, renewAt: now}
		}
	}
}
