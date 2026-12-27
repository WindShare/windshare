// Package nativepeer assembles demand-owned native connectivity resources.
// It reports changed facts; the PeerSet alone decides whether to start an attempt.
package nativepeer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/connectivity/socketauthority"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/observationstream"
)

const (
	MaximumPaths = 64
	WaveLifetime = 120 * time.Second
)

type AttemptRequest struct {
	Configuration     pion.Configuration
	ProtocolSessionID [16]byte
	Binding           v2signal.Binding
}

// NetworkMonitor provides concurrency-safe network state polling.
type NetworkMonitor interface {
	Poll(context.Context, time.Time) (networkstate.Snapshot, bool, error)
}

type networkSubscriber interface {
	Subscribe() (<-chan networkstate.Snapshot, func())
	Current() networkstate.Snapshot
}

type networkSnapshotter interface {
	Snapshot(context.Context) (networkstate.Snapshot, error)
}

type pathLookupProvider interface {
	PathLookup() networkstate.PathLookup
}

type Config struct {
	Admission           *Admission
	Connect             func(pion.Configuration, pionpeer.AttemptConfig) (*pionpeer.Connection, error)
	Monitor             NetworkMonitor
	Sockets             *socketauthority.Authority
	Pool                func() icepolicy.ICEEndpointPool
	Reachability        *reachability.Authority
	Discovery           *gateway.Discovery
	Now                 func() time.Time
	ObservationCapacity int
	Side                string
}

// Change coalesces orthogonal path facts delivered through a single-slot mailbox.
// Local and remote notices are kept separate so coalescing never drops a network
// transition or echoes a remote mapping notice back to the peer.
type Change struct {
	LocalNetworkChanged  bool
	LocalMappingReady    bool
	RemoteNetworkChanged bool
	RemoteMappingReady   bool
	Retired              bool
	NetworkGenerationID  uint64
	// A previously unbound source can gain a new exit while all installed
	// ports remain valid. The notice belongs to that surviving allocation.
	RetrySource netip.Addr
}

func (c Change) ReplacesNetwork() bool {
	return c.LocalNetworkChanged && !c.RetrySource.IsValid()
}

func (c Change) hasLocalControl() bool {
	return c.LocalNetworkChanged || c.LocalMappingReady
}

type pathKey struct {
	session [16]byte
	path    v2signal.PeerPathID
}
type pathPermissions struct {
	translated bool
	host       bool
}

func (p pathPermissions) any() bool { return p.translated || p.host }

type pathResources struct {
	pathAllocation
	localSequence, remoteSequence uint64
	remoteGeneration              [16]byte
	remoteDemand                  bool
	retired                       bool
	remoteExpires, holdUntil      time.Time
	generation                    uint64
	content                       bool
	provider                      *PreparedAttempt
	recoverySequence              uint64
	demandIDs                     map[reachability.Endpoint]string
	permissions                   pathPermissions
	changes                       chan Change
	attempts                      map[*PreparedAttempt]struct{}
	wave                          profileWave
}
type NativePeerConnectivity struct {
	mu                    sync.Mutex
	yielding              bool
	cleanup               sync.WaitGroup
	graceCleanup          graceCleanupScope
	operations            sync.WaitGroup
	maintWG               sync.WaitGroup
	maintainers           int
	maintCancel           context.CancelFunc
	maintDone             chan struct{}
	maintDraining         chan struct{}
	maintWake             chan struct{}
	sessionWaiters        map[[16]byte]map[uint64]chan struct{}
	nextWaiterID          uint64
	producer              observationstream.Producer[Observation]
	observations          observationstream.Consumer[Observation]
	closed                bool
	prewarmed             map[[16]byte]bool
	primaryYieldedIn      map[[16]byte]uint64
	config                Config
	pathLookup            networkstate.PathLookup
	paths                 map[pathKey]*pathResources
	facts                 *icepolicy.FactStore
	lastObservation       uint64
	generation            uint64
	automaticReachability bool
	addresses             localAddressPlan
}

var ErrCapacityRequired = errors.New("native connectivity requires admission")

func New(config Config) (*NativePeerConnectivity, error) {
	if config.Admission == nil {
		return nil, ErrCapacityRequired
	}
	if config.Monitor == nil {
		config.Monitor = networkstate.NewMonitor(nil, networkstate.DefaultDebounce)
	}
	if config.Discovery == nil {
		config.Discovery = gateway.NewDiscovery(nil)
	}
	if config.Connect == nil {
		config.Connect = pionpeer.NewPeerConnection
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	owner := &NativePeerConnectivity{
		config:                config,
		paths:                 make(map[pathKey]*pathResources),
		prewarmed:             make(map[[16]byte]bool),
		primaryYieldedIn:      make(map[[16]byte]uint64),
		maintWake:             make(chan struct{}, 1),
		sessionWaiters:        make(map[[16]byte]map[uint64]chan struct{}),
		automaticReachability: config.Reachability == nil,
	}
	if monitor, ok := config.Monitor.(pathLookupProvider); ok {
		owner.pathLookup = monitor.PathLookup()
	}
	if config.ObservationCapacity > 0 {
		capacity := min(config.ObservationCapacity, DefaultObservationCapacity)
		owner.producer, owner.observations, _ = observationstream.New[Observation](observationstream.Capacity(capacity))
	}
	if owner.config.Sockets == nil {
		owner.config.Sockets = socketauthority.New(socketauthority.Config{})
	}
	return owner, nil
}
func (n *NativePeerConnectivity) pathLocked(key pathKey) (*pathResources, error) {
	if n.closed {
		return nil, errors.New("native peer connectivity closed")
	}
	if key.path == (v2signal.PeerPathID{}) {
		return nil, errors.New("native peer path identity is zero")
	}
	if path := n.paths[key]; path != nil {
		if path.retired {
			return nil, errors.New("native peer path retired")
		}
		return path, nil
	}
	if len(n.paths) >= MaximumPaths {
		return nil, errors.New("native peer path capacity exhausted")
	}
	path := &pathResources{changes: make(chan Change, 1)}
	n.paths[key] = path
	return path, nil
}

// Demand is the only authority for gateway work. Browsing can allocate an ICE
// path but cannot turn a speculative connection into a router mapping request.
func (n *NativePeerConnectivity) SetDemand(session [16]byte, path v2signal.PeerPathID, content bool) (<-chan Change, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	resources, err := n.pathLocked(pathKey{session, path})
	if err != nil {
		return nil, err
	}
	changed := resources.content != content
	resources.content = content
	if changed {
		n.observeLifecycleLocked(pathKey{session, path}, resources, DemandChanged, 0)
	}
	added := n.refreshDemandLocked(pathKey{session, path}, resources)
	if (changed || added) && resources.content && resources.lease != nil {
		if !resources.connected() {
			resources.refreshMappingsLocked()
		}
		n.wakeMaintenance()
	}
	return resources.changes, nil
}
func (n *NativePeerConnectivity) Generation(session [16]byte, path v2signal.PeerPathID) uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	if resource := n.paths[pathKey{session, path}]; resource != nil {
		return resource.generation
	}
	return 0
}

// NetworkGeneration identifies the current plan for fresh allocations.
// A surviving path keeps the identity of its own ports across plan changes.
func (n *NativePeerConnectivity) NetworkGeneration() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.generation
}
func (n *NativePeerConnectivity) NewPeerConnection(ctx context.Context, request AttemptRequest) (*pionpeer.Connection, error) {
	prepared, err := n.PrepareAttempt(ctx, request)
	if err != nil {
		return nil, err
	}
	defer prepared.Close()
	return prepared.Start(ctx)
}
func (n *NativePeerConnectivity) refreshNetwork(ctx context.Context) error {
	var (
		snapshot networkstate.Snapshot
		err      error
	)
	// Prefer Snapshot on clock-owning monitors (such as networkstate.Watcher) so
	// freshness checks sample time inside the watcher lock instead of passing a
	// pre-wait timestamp that can lag behind a concurrent cold-start sample.
	if snap, ok := n.config.Monitor.(networkSnapshotter); ok {
		snapshot, err = snap.Snapshot(ctx)
	} else {
		snapshot, _, err = n.config.Monitor.Poll(ctx, n.config.Now())
	}
	if err != nil {
		return err
	}
	n.applySnapshot(snapshot)
	return nil
}

// applySnapshot advances local network generation monotonically. It returns
// true only when an established generation transitions to a newer one so
// maintenance callers reconcile active paths without duplicating baseline setup.
func (n *NativePeerConnectivity) applySnapshot(snapshot networkstate.Snapshot) bool {
	var cancelGrace context.CancelFunc
	var retired []*socketauthority.Lease
	defer func() {
		if cancelGrace != nil {
			cancelGrace()
		}
		// Providers retain their own references through teardown. Drop the
		// path references outside n.mu because the last close waits for I/O.
		for _, lease := range retired {
			_ = lease.Close()
		}
	}()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || snapshot.GenerationID() <= n.lastObservation {
		return false
	}
	plan := hostaddress.PlanFor(snapshot)
	var retained int
	var transition hostaddress.Transition
	var checks routeChecks
	for n.generation != 0 {
		previous := n.lastObservation
		transition = plan.TransitionFrom(n.addresses.inputs)
		checks = n.checkRoutesLocked(plan, transition)
		// Another sample can settle while the system lookup runs. Rebase
		// on an intervening observation and discard superseded work.
		if n.closed || snapshot.GenerationID() <= n.lastObservation {
			return false
		}
		if previous == n.lastObservation {
			break
		}
	}
	n.lastObservation = snapshot.GenerationID()
	if n.generation != 0 {
		bindings := n.reconcileBindingsLocked(transition, checks)
		retained = bindings.Retained
		if retained > 0 && !transition.SamePrimaryBindings() {
			n.notifyRecoveryLocked(plan, transition)
		}
		if n.canRetainNetworkLocked(transition, bindings) {
			n.retainNetworkLocked(plan, retained)
			return false
		}
	}

	previous := n.generation
	n.generation = snapshot.GenerationID()
	n.facts = icepolicy.NewFactStore(fmt.Sprint(n.generation))
	n.addresses = planLocalAddresses(n.generation, plan)
	// Generation-wide retirement is safe only after the last survivor is gone.
	if retained == 0 {
		cancelGrace = n.replaceAllocationsLocked(previous, transition)
	}
	if n.automaticReachability && (retained == 0 || !transition.SameGateways) {
		n.config.Reachability.SetGateways(n.generation, n.config.Discovery.Gateways(snapshot, n.observeReachability))
	}
	if previous == 0 {
		return false
	}
	for key, path := range n.paths {
		if lease := n.reconcilePathNetworkLocked(key, path, transition); lease != nil {
			retired = append(retired, lease)
		}
	}
	slog.Debug("direct_network_changed", "generation", previous, "next_generation", n.generation,
		"detached_leases", len(retired), "retained_allocations", retained, "same_gateways", transition.SameGateways)
	return true
}

func (n *NativePeerConnectivity) reconcileBindingsLocked(change hostaddress.Transition, checks routeChecks) socketauthority.BindingChanges {
	var mappings reachability.RetainedMappings
	if !change.SameGateways {
		mappings = n.config.Reachability.RetainMappingRoutes(change)
	}
	decisions := n.selectionDecisionsLocked(change, checks, mappings)
	bindings := n.config.Sockets.ReconcileBindings(change, decisions)
	// Full replacement retires the generation in RetireSockets. Surviving
	// allocations can rebind an identical port, so settle their old writes
	// against this transition before exposing the new gateway catalog.
	if bindings.Retained == 0 {
		return bindings
	}
	if !change.SameGateways || bindings.LostPorts() {
		n.reconcileMappingBindingsLocked(mappings, bindings)
	}
	if !change.SameGateways {
		n.config.Reachability.RetainGateways(change)
	}
	return bindings
}

func (n *NativePeerConnectivity) canRetainNetworkLocked(change hostaddress.Transition, bindings socketauthority.BindingChanges) bool {
	if bindings.Changed() || !change.SameAdmission || !change.SameGateways {
		return false
	}
	// A waiting path has no socket to validate. Advance its generation
	// so it can use the new exit without waiting for a retry timer.
	return change.SameForwarding || bindings.Retained > 0 && !n.waitingForNetworkLocked()
}

func (n *NativePeerConnectivity) replaceAllocationsLocked(previous uint64, change hostaddress.Transition) context.CancelFunc {
	old := n.config.Reachability
	if previous != 0 {
		n.config.Sockets.Retire(previous)
		old.RetireSockets(previous, change)
	}
	if !n.automaticReachability {
		return nil
	}
	config := reachability.Config{Now: n.config.Now, Observe: n.observeReachability}
	if old == nil {
		n.config.Reachability = reachability.New(config)
	} else {
		n.config.Reachability = old.Successor(config)
		n.scheduleRetiredAuthorityCloseLocked(old)
	}
	return n.graceCleanup.takeCancel()
}

func (n *NativePeerConnectivity) keepAllocationLocked(path *pathResources) bool {
	if path.lease == nil || path.lease.Retired() || n.obsoleteIdleLocked(path) {
		return false
	}
	// An existing host-only socket cannot gain public discovery in place.
	// Only an unfinished negotiation needs to restart to use that exit.
	standby := path.lease.HostOnly()
	return !standby.IsValid() || !slices.Contains(n.addresses.sockets.Primary, standby) || path.connected()
}

func (n *NativePeerConnectivity) reconcilePathNetworkLocked(key pathKey, path *pathResources, change hostaddress.Transition) *socketauthority.Lease {
	keep := n.keepAllocationLocked(path)
	for attempt := range path.attempts {
		// A superseded provider can still own different ports on this path.
		// A queued attempt has only a frozen reservation to validate.
		if attempt.allocation != nil {
			if attempt.allocation.Retired() || (!keep && attempt.allocation.SameAllocation(path.lease)) {
				attempt.cancel()
			}
		} else if !keep || !change.SameAdmission {
			attempt.cancel()
		}
	}
	if keep {
		return nil
	}
	slog.Debug("direct_path_network_changed", "session", key.session, "path", key.path,
		"generation", path.generation, "next_generation", n.generation, "allocated", path.lease != nil)
	n.detachProviderLocked(key, path)
	lease := n.detachLeaseLocked(path)
	n.notifyLocked(key.session, path, Change{LocalNetworkChanged: true, NetworkGenerationID: n.generation})
	return lease
}

// A path without sockets has no source to check. It must still learn about
// a new exit so recovery need not wait for a backoff timer.
func (n *NativePeerConnectivity) waitingForNetworkLocked() bool {
	for _, path := range n.paths {
		if !path.retired && path.lease == nil {
			return true
		}
	}
	return false
}

// Maintain is called by the demand owner. It never creates a PeerConnection or
// renews the application's demand lifetime.
func (n *NativePeerConnectivity) Maintain(ctx context.Context) {
	_ = n.refreshNetwork(ctx)
	n.refreshDemands()
	select {
	case changed := <-n.config.Discovery.Changes():
		n.refreshUnavailable(changed)
	default:
	}
	n.reconcileReachability(ctx)
}

// refreshDemands expires stale remote demand windows and synchronizes active
// path demand into the current reachability authority without blocking on I/O.
func (n *NativePeerConnectivity) refreshDemands() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.config.Now()
	active := false
	for key, path := range n.paths {
		if path.content && !path.activeContent(now) {
			path.content = false
			n.observeLifecycleLocked(key, path, DemandChanged, 0)
		}
		n.refreshDemandLocked(key, path)
		if path.lease != nil || path.content {
			active = true
		}
	}
	return active
}

func (n *NativePeerConnectivity) refreshUnavailable(changed []reachability.GatewayNetwork) {
	n.mu.Lock()
	authority := n.config.Reachability
	n.mu.Unlock()
	if authority != nil {
		authority.RefreshUnavailable(changed)
	}
}

func (n *NativePeerConnectivity) reconcileReachability(ctx context.Context) reachability.ReconcileResult {
	n.mu.Lock()
	authority := n.config.Reachability
	n.mu.Unlock()
	var result reachability.ReconcileResult
	if authority != nil {
		result = authority.Reconcile(ctx, n.mappingAvailable)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return reachability.ReconcileResult{}
	}
	for key, path := range n.paths {
		n.syncMappingReadyLocked(key, path)
	}
	return result
}
func mergeChange(pending, next Change) Change {
	generation := max(pending.NetworkGenerationID, next.NetworkGenerationID)
	if pending.Retired || next.Retired {
		return Change{Retired: true, NetworkGenerationID: generation}
	}
	// A newer local network generation retires prior-generation sockets and
	// gateway leases, so superseded local mapping readiness must not survive
	// across the transition. Likewise, a remote network switch supersedes any
	// unread remote mapping readiness from the remote's previous network.
	nextSupersedesLocal := next.ReplacesNetwork() ||
		(pending.NetworkGenerationID != 0 && next.NetworkGenerationID > pending.NetworkGenerationID)
	pendingSupersedesLocal := next.NetworkGenerationID != 0 && pending.NetworkGenerationID > next.NetworkGenerationID
	localMappingReady := (next.LocalMappingReady && !pendingSupersedesLocal) ||
		(pending.LocalMappingReady && !nextSupersedesLocal)
	remoteMappingReady := next.RemoteMappingReady || (pending.RemoteMappingReady && !next.RemoteNetworkChanged)
	var retrySource netip.Addr
	if !pending.ReplacesNetwork() && !next.ReplacesNetwork() {
		retrySource = pending.RetrySource
		if next.RetrySource.IsValid() {
			retrySource = next.RetrySource
		}
	}
	return Change{
		RetrySource:          retrySource,
		LocalNetworkChanged:  pending.LocalNetworkChanged || next.LocalNetworkChanged,
		LocalMappingReady:    localMappingReady,
		RemoteNetworkChanged: pending.RemoteNetworkChanged || next.RemoteNetworkChanged,
		RemoteMappingReady:   remoteMappingReady,
		NetworkGenerationID:  generation,
	}
}

func notify(path *pathResources, change Change) {
	select {
	case path.changes <- change:
		return
	default:
	}
	select {
	case pending := <-path.changes:
		change = mergeChange(pending, change)
	default:
	}
	select {
	case path.changes <- change:
	default:
	}
}

// Restoring a higher-ranked bind shifts slice positions, but the surviving
// socket must keep its gateway demand and any probe already in flight.
func demandID(key pathKey, endpoint reachability.Endpoint) string {
	return hex.EncodeToString(key.session[:]) + ":" + hex.EncodeToString(key.path[:]) + fmt.Sprint(":", endpoint.Protocol, ":", endpoint.Local)
}
func (n *NativePeerConnectivity) ClosePath(session [16]byte, path v2signal.PeerPathID) {
	n.mu.Lock()
	key := pathKey{session, path}
	resource := n.paths[key]
	if resource == nil {
		n.mu.Unlock()
		return
	}
	attempts := n.detachPathLocked(key, resource)
	n.mu.Unlock()
	abortAttempts(attempts)
}
func (n *NativePeerConnectivity) detachPathLocked(key pathKey, resource *pathResources) []*PreparedAttempt {
	delete(n.paths, key)
	attempts := make([]*PreparedAttempt, 0, len(resource.attempts))
	for attempt := range resource.attempts {
		attempt.cancel()
		attempts = append(attempts, attempt)
	}
	n.observeLifecycleLocked(key, resource, PathClosed, 0)
	n.releaseLeaseLocked(resource)
	return attempts
}

func abortAttempts(attempts []*PreparedAttempt) {
	for _, attempt := range attempts {
		attempt.abort()
	}
}
func (n *NativePeerConnectivity) CloseSession(session [16]byte) {
	n.mu.Lock()
	delete(n.prewarmed, session)
	delete(n.primaryYieldedIn, session)
	var paths []v2signal.PeerPathID
	for key := range n.paths {
		if key.session == session {
			paths = append(paths, key.path)
		}
	}
	n.mu.Unlock()
	for _, path := range paths {
		n.ClosePath(session, path)
	}
}

func (n *NativePeerConnectivity) withdrawReachabilityLocked(path *pathResources) {
	for _, id := range path.demandIDs {
		n.config.Reachability.Withdraw(id)
	}
	path.demandIDs = nil
}

// The last installed generation remains available for replacement observations
// even after its sockets and mapping permissions have been detached.
func (n *NativePeerConnectivity) detachLeaseLocked(path *pathResources) *socketauthority.Lease {
	lease := path.lease
	n.withdrawReachabilityLocked(path)
	path.pathAllocation = pathAllocation{}
	path.permissions = pathPermissions{}
	return lease
}

func (n *NativePeerConnectivity) releaseLeaseLocked(path *pathResources) {
	path.provider = nil
	// A lease can be advertised before the whole gateway pass settles. Check
	// mapping presence before withdrawing demand (Facts filters by live demand),
	// then withdraw before arming the grace timer so the timer cannot fire ahead
	// of the authority's recorded grace deadline.
	scheduleGrace := !n.closed && (path.permissions.any() || n.hasMappingLocked(path))
	_ = n.detachLeaseLocked(path).Close()
	if scheduleGrace {
		n.scheduleGraceReconcileLocked()
	}
}
