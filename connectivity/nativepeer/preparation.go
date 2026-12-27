package nativepeer

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
)

// PreparedAttempt owns an admitted application opportunity. Separation from Start
// lets receivers queue before signaling; an incoming sender offer instead queues
// within its already-running preparation deadline. Neither spends ICE time.
type PreparedAttempt struct {
	native                *NativePeerConnectivity
	request               AttemptRequest
	generation            uint64
	facts                 *icepolicy.FactStore
	pool                  icepolicy.ICEEndpointPool
	profile               icepolicy.AttemptICEProfile
	key                   pathKey
	path                  *pathResources
	ctx                   context.Context
	cancel                context.CancelFunc
	mu                    sync.Mutex
	permit                *attemptPermit
	transferred, released bool
	stop                  func()
	done                  chan struct{}
	finishOnce            sync.Once
	// Protected by native.mu. A warm retry inherits ports and gateway leases
	// but must select its own pair and obtain its own authenticated admission.
	allocation      *socketauthority.Lease
	claim           *socketauthority.ICEClaim
	admittedDirect  bool
	selected        *selectedPair
	refreshMappings func()
}

func (p *PreparedAttempt) Matches(session [16]byte, binding v2signal.Binding) bool {
	return p != nil && p.request.ProtocolSessionID == session && p.request.Binding == binding
}

// NetworkGenerationID reports the immutable local network generation bound when
// this attempt was prepared, letting callers distinguish replacement leases
// without re-querying or mutating native demand state.
func (p *PreparedAttempt) NetworkGenerationID() uint64 {
	if p == nil {
		return 0
	}
	return p.generation
}

func (n *NativePeerConnectivity) PrepareAttempt(ctx context.Context, request AttemptRequest) (*PreparedAttempt, error) {
	return n.PrepareAttemptWithin(ctx, request, QueueBudget)
}

// PrepareAttemptWithin admits immediately available resources even when no queue time remains.
func (n *NativePeerConnectivity) PrepareAttemptWithin(ctx context.Context, request AttemptRequest, queueWait time.Duration) (*PreparedAttempt, error) {
	if ctx == nil || queueWait < 0 || request.ProtocolSessionID == ([16]byte{}) || request.Binding.Validate() != nil {
		return nil, errors.New("invalid native peer attempt")
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil, ErrAdmission
	}
	n.operations.Add(1)
	n.mu.Unlock()
	defer n.operations.Done()
	wait, cancelWait := context.WithCancelCause(ctx)
	defer cancelWait(context.Canceled)
	if queueWait > 0 {
		stopQueue := n.config.Admission.clock.AfterFunc(min(queueWait, QueueBudget), func() { cancelWait(context.DeadlineExceeded) })
		defer stopQueue()
		err := n.refreshNetwork(wait)
		if cause := context.Cause(wait); cause != nil {
			return nil, cause
		}
		if err != nil {
			return nil, err
		}
	}
	n.mu.Lock()
	// A network change can supersede a poll before this lock is acquired.
	// Retries use the generation of the frozen plan, which may predate the
	// most recent observation of unused addresses.
	generation := n.generation
	if generation == 0 {
		n.mu.Unlock()
		return nil, ErrAdmission
	}
	key := pathKey{request.ProtocolSessionID, request.Binding.PeerPathID}
	path, err := n.pathLocked(key)
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	n.noteRecoveryLocked(key, path, request.Binding)
	// A warm retry inherits both ports and their ICE evidence. Overlapping
	// owners need a new allocation and must use the latest network plan.
	facts := n.facts
	if path.lease != nil && path.generation != generation &&
		path.admission.SameAdmission(n.addresses.inputs.Selection) && path.lease.ActiveClaim() == nil && !path.lease.Retired() {
		generation = path.generation
		facts = path.facts
	}
	// Freeze the trusted pool before queuing. A failed bind can remove a
	// family, so only the upper bound on discovery work is known here.
	plan := n.addresses.sockets
	var pool icepolicy.ICEEndpointPool
	stunReserve := 0
	if len(plan.Primary) > 0 {
		stunReserve = MaximumSTUNEndpointsPerAttempt
		if n.config.Pool != nil {
			pool = n.config.Pool()
		} else {
			pool = icepolicy.DefaultPool()
		}
	}
	sockets, err := n.config.Sockets.Request(key.session, generation, [16]byte(key.path), plan)
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	prepared := &PreparedAttempt{
		native: n, request: request, generation: generation, facts: facts, pool: pool,
		key: key, path: path, ctx: lifetime, cancel: cancel, done: make(chan struct{}),
	}
	if path.attempts == nil {
		path.attempts = make(map[*PreparedAttempt]struct{})
	}
	path.attempts[prepared] = struct{}{}
	context.AfterFunc(lifetime, prepared.Close)
	n.mu.Unlock()
	stop := context.AfterFunc(lifetime, func() { cancelWait(context.Canceled) })
	defer stop()
	subject := Subject{ProtocolSessionID: key.session, PeerPathID: [16]byte(key.path), AttemptID: [16]byte(request.Binding.AttemptID), AttemptSequence: request.Binding.AttemptSequence, NetworkGenerationID: generation, Side: n.config.Side}
	permit, err := n.config.Admission.acquirePurpose(wait, prepared, stunReserve, sockets, func(facts AdmissionFacts) { n.producer.TryPublish(Observation{Subject: subject, Admission: &facts}) }, queueWait)
	if err != nil {
		prepared.Close()
		return nil, err
	}
	prepared.mu.Lock()
	prepared.permit = permit
	if !prepared.released {
		prepared.stop = n.config.Admission.clock.AfterFunc(PermitLifetime, func() { prepared.cancel(); prepared.Close() })
	}
	if prepared.released {
		permit.release()
	}
	prepared.mu.Unlock()
	if err := context.Cause(wait); err != nil {
		prepared.Close()
		return nil, err
	}
	return prepared, nil
}

func (p *PreparedAttempt) release() {
	p.mu.Lock()
	p.released = true
	permit, stop := p.permit, p.stop
	p.stop = nil
	p.mu.Unlock()
	if stop != nil {
		stop()
	}
	permit.release()
}

// Close abandons a preparation which has not transferred to a pionpeer.
// Once Start succeeds, provider close or authenticated lane admission settles it.
func (p *PreparedAttempt) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	transferred := p.transferred
	p.mu.Unlock()
	if transferred {
		return
	}
	p.finish()
}
func (p *PreparedAttempt) finish() {
	p.finishOnce.Do(func() {
		p.release()
		p.cancel()
		p.native.mu.Lock()
		p.refreshMappings = nil
		delete(p.path.attempts, p)
		obsolete := p.native.detachObsoleteIdleLocked(p.path)
		p.native.mu.Unlock()
		_ = obsolete.Close()
		close(p.done)
	})
}
func (p *PreparedAttempt) abort() {
	p.cancel()
	p.Close()
	<-p.done
}

func (p *PreparedAttempt) providerClosed() {
	p.release()
	p.cancel()
	n := p.native
	n.mu.Lock()
	var obsolete *socketauthority.Lease
	if !n.closed && p.path.provider == p {
		n.detachProviderLocked(p.key, p.path)
		obsolete = n.detachObsoleteIdleLocked(p.path)
	}
	n.mu.Unlock()
	_ = obsolete.Close()
}

// A surviving provider can finish on an older, smaller socket set. Once
// idle, keeping ports that cannot serve the next admission would strand
// capacity needed for its replacement.
func (n *NativePeerConnectivity) obsoleteIdleLocked(path *pathResources) bool {
	if path.lease == nil || path.provider != nil {
		return false
	}
	if path.lease.Retired() {
		return true
	}
	if path.generation == n.generation || path.admission.SameAdmission(n.addresses.inputs.Selection) {
		return false
	}
	for attempt := range path.attempts {
		if attempt.allocation.SameAllocation(path.lease) && attempt.ctx.Err() == nil {
			return false
		}
	}
	return true
}

func (n *NativePeerConnectivity) detachObsoleteIdleLocked(path *pathResources) *socketauthority.Lease {
	if !n.obsoleteIdleLocked(path) {
		return nil
	}
	return n.detachLeaseLocked(path)
}

func (p *PreparedAttempt) Start(ctx context.Context) (*pionpeer.Connection, error) {
	if p == nil || ctx == nil {
		return nil, ErrAdmission
	}
	p.mu.Lock()
	if p.transferred || p.released {
		p.mu.Unlock()
		return nil, ErrAdmission
	}
	p.transferred = true
	p.mu.Unlock()
	connection, err := p.connect(ctx)
	if err != nil {
		p.finish()
		return nil, err
	}
	go func() { <-p.ctx.Done(); _ = connection.Close() }()
	return connection, nil
}

// The receiver may have gained or lost its other direct path while this
// attempt was queued. Only spend ordinary headroom if it is still needed.
func (p *PreparedAttempt) activateSocketsLocked(ctx context.Context) (*socketauthority.Lease, error) {
	n := p.native
	if !p.canStartLocked(ctx) {
		return nil, errors.Join(ErrAdmission, ctx.Err(), p.ctx.Err())
	}
	if done := p.reclaimPrimaryLocked(ctx); done != nil {
		// Provider teardown re-enters the native owner. Demand, generation
		// and coverage may all change before the slot is actually released.
		n.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		case <-p.ctx.Done():
		}
		n.mu.Lock()
		if !p.canStartLocked(ctx) {
			return nil, errors.Join(ErrAdmission, ctx.Err(), p.ctx.Err())
		}
	}
	priority := socketauthority.OrdinaryRecovery
	if p.path.lease != nil && n.hasOtherDirectLocked(p.key) {
		priority = socketauthority.SpareCapacity
	}
	return p.permit.sockets.ActivatePlan(n.addresses.sockets, priority)
}

func (p *PreparedAttempt) canStartLocked(ctx context.Context) bool {
	n := p.native
	return !n.closed && ctx.Err() == nil && p.ctx.Err() == nil && n.paths[p.key] == p.path &&
		!p.path.retired && (n.generation == p.generation || p.path.lease != nil && p.path.generation == p.generation)
}

func (p *PreparedAttempt) connect(ctx context.Context) (*pionpeer.Connection, error) {
	n := p.native
	n.mu.Lock()
	path := p.path
	lease, err := p.activateSocketsLocked(ctx)
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	// Two preparations can reserve the same idle ports before either starts.
	// A losing start cannot retire the provider that won the exclusive claim.
	if lease.ActiveClaim() != nil {
		n.mu.Unlock()
		_ = lease.Close()
		return nil, socketauthority.ErrActive
	}
	var staleLease *socketauthority.Lease
	if !path.lease.SameAllocation(lease) {
		staleLease = n.detachLeaseLocked(path)
		path.pathAllocation = n.addresses.allocation(lease)
		path.facts = p.facts
		previous := path.generation
		path.generation = p.generation
		n.detachProviderLocked(p.key, path)
		if previous != p.generation {
			n.observeLifecycleLocked(p.key, path, NetworkChanged, previous)
		}
	} else {
		// Claim release can wake a serialized retry before OnClosed runs.
		n.detachProviderLocked(p.key, path)
		staleLease = lease
	}
	// Prepare optional passive TCP listeners before refreshing reachability so
	// UPnP/PCP/NAT-PMP can map TCP alongside UDP; capacity/bind failures leave
	// the mandatory UDP path intact.
	_ = path.lease.PrepareTCP()
	p.profile = n.selectProfileLocked(path, p.pool, p.request.Binding.AttemptSequence)
	p.pool = icepolicy.ICEEndpointPool{}
	iceConfiguration, err := iceconfig.NewDirect(p.profile.URLs())
	if err == nil {
		err = p.permit.commitSTUN(p.profile.EndpointCount())
	}
	if err != nil {
		n.mu.Unlock()
		_ = staleLease.Close()
		return nil, err
	}
	allocation := path.lease
	p.allocation = allocation
	config := pionpeer.AttemptConfig{ProtocolSessionID: p.key.session, PeerPathID: [16]byte(p.key.path), AttemptID: [16]byte(p.request.Binding.AttemptID),
		NetworkGenerationID: path.generation, ICEProfileID: p.profile.ID(), ICE: iceConfiguration, SocketLease: path.lease, MappedEndpoints: n.mappedLocked(path),
		CurrentMappings: func() []pionpeer.MappedEndpoint { return p.currentMappings(allocation) }}
	// Release admission capacity synchronously inside Connection.Close so an
	// immediate retry never observes stale concurrency/active-time accounting
	// while a candidate observation or concurrent Close is still in flight.
	// Keeping finish on ProviderClosed preserves ClosePath's wait for terminal
	// observation delivery before CompleteObservations cuts the stream.
	config.OnClosed = p.providerClosed
	observer := p.attemptObserver()
	config.Observe = func(event pionpeer.Event) {
		observer(event)
		if event.Milestone == pionpeer.ProviderClosed {
			p.finish()
		}
	}
	tcp := allocation.TCP()
	n.publishEndpointsLocked(p.key, path)
	n.mu.Unlock()
	_ = staleLease.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connection, err := n.config.Connect(p.request.Configuration, config)
	// The provider retries missing listeners before claiming ICE. A new
	// immutable mux survives even if the provider subsequently fails.
	if allocation.TCP() != tcp {
		n.mu.Lock()
		if p.currentAllocationLocked(allocation) {
			n.publishEndpointsLocked(p.key, path)
		}
		n.mu.Unlock()
	}
	if err != nil {
		if connection != nil {
			_ = connection.Close()
		}
		return nil, err
	}
	if connection == nil {
		return nil, errors.New("native provider returned no connection")
	}
	n.mu.Lock()
	p.claim = allocation.ActiveClaim()
	if p.claim == nil || !p.canStartLocked(ctx) || !path.lease.SameAllocation(allocation) {
		n.mu.Unlock()
		_ = connection.Close()
		return nil, errors.Join(ErrAdmission, ctx.Err(), p.ctx.Err())
	}
	p.refreshMappings = connection.RefreshMappings
	path.provider = p
	n.mu.Unlock()
	return connection, nil
}
