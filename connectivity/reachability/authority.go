package reachability

import (
	"context"
	"errors"
	"slices"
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
	started        time.Time
	graceUntil     time.Time
	refreshPending bool
	restarts       map[string]uint32
	gateway        Gateway
	lease          Lease
	term           leaseTerm
	plan           gatewayPlan
	operationUntil time.Time
	cancel         context.CancelFunc
}
type Authority struct {
	mu             sync.Mutex
	maintenance    sync.Mutex
	observation    sync.Mutex
	config         Config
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
	config.Gateways = slices.Clone(config.Gateways)
	return &Authority{config: config, demands: make(map[string]Demand), resources: make(map[resourceKey]*resource), changes: make(chan struct{}, 1)}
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
	for id, d := range a.demands {
		if !d.Until.After(now) {
			delete(a.demands, id)
		}
	}
	for _, d := range a.demands {
		key := resourceKey{d.Endpoint, d.Scope}
		if !d.Direct && a.resources[key] == nil && len(a.resources) < a.config.Capacity {
			req := Request{Endpoint: d.Endpoint, Scope: d.Scope, Lifetime: a.config.LeaseTTL}
			plan := planGateways(a.config.Gateways, req)
			a.resources[key] = &resource{request: req, started: now, plan: plan}
		}
	}
	keys := make([]resourceKey, 0, len(a.resources))
	for key := range a.resources {
		keys = append(keys, key)
	}
	a.mu.Unlock()
	fastBudget := a.config.OperationTimeout / fastFallbackDivisor
	var fallbackPending atomic.Bool
	var workers sync.WaitGroup
	for _, key := range keys {
		workers.Go(func() {
			for step := range maxStepsPerPass {
				if step > 0 && a.config.Now().Sub(now) >= fastBudget {
					fallbackPending.Store(true)
					return
				}
				switch a.reconcileResource(ctx, key, onLeaseReady) {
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
func (a *Authority) reconcileResource(ctx context.Context, key resourceKey, onLeaseReady func(Fact)) stepOutcome {
	a.mu.Lock()
	r := a.resources[key]
	now := a.config.Now()
	if r.term.unconfirmedExpired(now) {
		// An ambiguous write does not authorize deleting a stale ID or
		// starting a fresh installation loop on every demand heartbeat.
		gatewayID := r.lease.GatewayID
		refresh := r.refreshPending
		r.forgetLease()
		if !refresh {
			r.plan.next = len(r.plan.order)
		}
		a.mu.Unlock()
		a.signal()
		a.emit(Event{Kind: "lease-expired", Endpoint: key.endpoint, Scope: key.scope, GatewayID: gatewayID})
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
			return stepDone
		}
		delete(a.resources, key)
		a.mu.Unlock()
		if r.gateway != nil {
			a.deleteLease(ctx, r)
		}
		return stepDone
	}
	r.graceUntil = time.Time{}
	if r.gateway != nil && now.Before(r.term.renewAt) {
		a.mu.Unlock()
		return stepDone
	}
	if ctx.Err() != nil || (r.gateway == nil && (r.plan.exhausted() || now.Sub(r.started) < a.config.HeadStart)) {
		a.mu.Unlock()
		return stepDone
	}
	r.operationUntil = minTime(a.demandUntil(key, now, r.gateway != nil), now.Add(a.config.OperationTimeout))
	if r.term.unconfirmed > 0 {
		// A delayed retry must not start using an expired handle.
		r.operationUntil = minTime(r.operationUntil, r.term.expires)
	}
	// Translate the injectable authority clock to a duration. This bounds the
	// real operation even when tests use a clock with a different wall epoch.
	budget := r.operationUntil.Sub(now)
	operation, cancel := context.WithTimeout(ctx, budget)
	r.cancel = cancel
	oldGateway := r.gateway
	oldLease := r.lease
	gateway := oldGateway
	if gateway == nil {
		gateway = r.plan.take()
	}
	a.mu.Unlock()
	var lease Lease
	err := ErrUnavailable
	issued := a.config.Now()
	if operation.Err() == nil && issued.Before(r.operationUntil) && gateway != nil {
		if oldGateway != nil {
			lease, err = gateway.Renew(operation, r.request, oldLease)
		} else {
			lease, err = gateway.Create(operation, r.request)
		}
		if err == nil && !validLease(lease, a.config.LeaseTTL) {
			a.deleteLease(operation, &resource{request: r.request, gateway: gateway, lease: lease})
			err = errors.Join(ErrInvalidResponse, ErrLeaseLost)
		}
	}
	cancel()
	if oldGateway == nil && err != nil {
		a.emit(Event{Kind: "gateway-unavailable", Endpoint: key.endpoint, Scope: key.scope, Error: err})
	}
	return a.finishResource(ctx, key, r, gatewayResult{gateway: gateway, oldGateway: oldGateway, oldLease: oldLease, lease: lease, issued: issued, err: err}, onLeaseReady)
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
	a.emit(Event{Kind: "lease-revoked", Endpoint: r.request.Endpoint, Scope: r.request.Scope, GatewayID: r.lease.GatewayID, Error: err})
	a.signal()
}
func (a *Authority) Close(ctx context.Context) {
	a.mu.Lock()
	a.closed = true
	clear(a.demands)
	a.cancelUnneeded(a.config.Now())
	a.mu.Unlock()
	a.Reconcile(ctx, nil)
}

type gatewayResult struct {
	gateway    Gateway
	oldGateway Gateway
	oldLease   Lease
	lease      Lease
	issued     time.Time
	err        error
}

func (a *Authority) finishResource(ctx context.Context, key resourceKey, r *resource, result gatewayResult, onLeaseReady func(Fact)) stepOutcome {
	gateway, oldGateway, oldLease := result.gateway, result.oldGateway, result.oldLease
	lease, issued, err := result.lease, result.issued, result.err
	a.mu.Lock()
	r.cancel = nil
	now := a.config.Now()
	// A reply already in flight at a sibling's restart must not resurrect the
	// old server epoch after that sibling invalidated published authority.
	if epoch, restarted := r.restarts[lease.GatewayID]; err == nil && restarted && lease.ServerEpoch > epoch && !lease.ServerRestarted {
		r.restarts = nil
		r.term.renewAt = now
		if oldGateway == nil {
			r.plan.next = max(0, r.plan.next-1)
		}
		a.mu.Unlock()
		a.signal()
		a.emit(Event{Kind: "lease-superseded", Endpoint: key.endpoint, Scope: key.scope, GatewayID: lease.GatewayID})
		return stepDone
	}
	r.restarts = nil
	stillNeeded := !a.closed && a.needed(key, now, oldGateway != nil) && key.endpoint.Generation > a.retiredThrough
	if err != nil || gateway == nil || !validLease(lease, a.config.LeaseTTL) {
		refreshing := r.refreshPending
		failure := a.failResource(r, stillNeeded, err, now)
		lost := oldGateway != nil && r.gateway == nil
		// Request an immediate follow-up pass whenever creation failed and
		// another gateway remains in the plan. A catalog refresh rewinds the
		// plan, so yield the current pass instead of re-entering step 0 inline.
		outcome := failureOutcome(ctx, oldGateway, stillNeeded, r.plan.exhausted(), refreshing, err)
		a.mu.Unlock()
		if lost {
			a.signal()
			a.emit(Event{Kind: "lease-lost", Endpoint: key.endpoint, Scope: key.scope, GatewayID: oldLease.GatewayID, Error: err})
		}
		a.emit(failure)
		return outcome
	}
	if lease.ServerRestarted {
		a.invalidateRestartedLeases(key, r, lease, now)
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
		return stepDone
	}
	if onLeaseReady != nil && (oldGateway == nil || lease.External != oldLease.External) {
		onLeaseReady(fact)
	}
	a.emit(Event{Kind: "lease-ready", Endpoint: key.endpoint, Scope: key.scope, GatewayID: lease.GatewayID, ServerEpoch: lease.ServerEpoch, ServerRestarted: lease.ServerRestarted})
	a.signal()
	return stepDone
}

func failureOutcome(ctx context.Context, oldGateway Gateway, stillNeeded, exhausted, refreshing bool, err error) stepOutcome {
	if ctx.Err() != nil || oldGateway != nil || !stillNeeded || exhausted || errors.Is(err, context.Canceled) {
		return stepDone
	}
	if refreshing {
		return stepYieldFallback
	}
	return stepContinue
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
