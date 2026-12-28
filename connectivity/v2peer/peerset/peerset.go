package peerset

import (
	"context"
	"crypto/rand"
	"io"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session/peerslot"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
)

type Timer interface {
	C() <-chan time.Time
	Stop()
}
type Clock interface {
	Now() time.Time
	NewTimer(time.Duration) Timer
}
type systemClock struct{}
type systemTimer struct{ *time.Timer }

func (systemClock) Now() time.Time                 { return time.Now() }
func (systemClock) NewTimer(d time.Duration) Timer { return systemTimer{time.NewTimer(d)} }
func (t systemTimer) C() <-chan time.Time          { return t.Timer.C }
func (t systemTimer) Stop()                        { t.Timer.Stop() }

type Attempt interface {
	Done() <-chan struct{}
	Lane() (session.LaneIdentity, bool)
	Outcome() v2peer.ReceiverAttemptOutcome
	Err() error
	Close() error
}
type Starter func(context.Context, v2signal.Binding) (Attempt, error)
type PreparedStarter struct {
	Start               Starter
	Close               func()
	NetworkGenerationID uint64
}

// A zero queue allowance requires a synchronous capacity decision.
type Preparer func(context.Context, v2signal.Binding, time.Duration) (PreparedStarter, error)
type Demand uint8

const (
	NoDemand Demand = iota
	BrowseDemand
	ContentDemand
)

// WavePolicy controls how a primary direct recovery path behaves when a
// network's recovery wave or shared budget exhausts. Optional
// ThroughputExploration probes are governed solely by ConnectionPurpose.
type WavePolicy uint8

const (
	// WaveRetryContinuous waits RefillWindow after an exhausted wave and
	// restarts a fresh wave immediately on local network changes.
	WaveRetryContinuous WavePolicy = iota
	// WaveSinglePerNetwork stops with ErrWaveExhausted when a network's wave
	// exhausts or budget is depleted, while still giving each replacement local
	// network its own bounded wave (P2P-only mode).
	WaveSinglePerNetwork
)

func (p *Path) stopsAfterWave() bool {
	return p.config.Purpose == v2signal.ThroughputExploration || p.config.WavePolicy == WaveSinglePerNetwork
}

type Result struct {
	Scope      protocolsession.PeerFailureRecoveryScope
	Cause      error
	Stopped    bool
	outcome    v2peer.ReceiverAttemptOutcome
	hasOutcome bool
}

// AttemptOutcome returns the sealed v2peer attempt outcome when this result
// settled from a completed peer attempt, preserving its authenticated
// disposition and diagnostic metadata across the peerset boundary.
func (r Result) AttemptOutcome() (v2peer.ReceiverAttemptOutcome, bool) {
	return r.outcome, r.hasOutcome
}

type Config struct {
	Budget *Budget
	Clock  Clock
	Random io.Reader
}

type PeerPathControlSender interface {
	SendPeerPathControl(context.Context, []byte) error
}

type PeerPathControlSession interface {
	PeerPathControlSender
	SetPeerPathControlHandler(func(context.Context, []byte) error)
}

// ContentLaneOwner keeps adopted data transports under session ownership;
// ending negotiation alone cannot retire an admitted lane.
type ContentLaneOwner interface {
	LaneSet() *transferlanes.Set
	DetachLane(session.LaneIdentity) bool
	UsableLaneDone(session.LaneIdentity) (<-chan struct{}, bool)
}

type PathConfig struct {
	attemptBudget time.Duration
	Trace         diagnostics.Sink
	Purpose       v2signal.ConnectionPurpose
	Budget        *Budget
	Native        *nativepeer.NativePeerConnectivity
	Controls      PeerPathControlSender
	SessionID     protocolsession.ProtocolSessionID
	PeerPathID    v2signal.PeerPathID
	Start         Starter
	Prepare       Preparer
	Demand        Demand
	WavePolicy    WavePolicy
	Content       ContentLaneOwner
}

func (p *Path) attemptBudget() time.Duration {
	if p.config.attemptBudget == 0 {
		return DefaultAttemptBudget
	}
	return p.config.attemptBudget
}

func (p *Path) minimumOpportunity() time.Duration {
	return min(MinimumAttemptOpportunity, p.attemptBudget())
}

func (p *Path) budget() *Budget {
	if p.config.Budget != nil {
		return p.config.Budget
	}
	return p.owner.config.Budget
}

type pathKey struct {
	session protocolsession.ProtocolSessionID
	path    v2signal.PeerPathID
}
type PeerSet struct {
	sequence  uint64
	mu        sync.Mutex
	config    Config
	paths     map[pathKey]*Path
	prewarmed map[protocolsession.ProtocolSessionID]bool
	slots     map[protocolsession.ProtocolSessionID]*peerslot.Pool
}

func New(config Config) (*PeerSet, error) {
	if config.Clock == nil {
		config.Clock = systemClock{}
	}
	if config.Budget == nil {
		config.Budget = NewBudget(config.Clock.Now())
	}
	if config.Random == nil {
		config.Random = rand.Reader
	}
	return &PeerSet{config: config, paths: make(map[pathKey]*Path), prewarmed: make(map[protocolsession.ProtocolSessionID]bool), slots: make(map[protocolsession.ProtocolSessionID]*peerslot.Pool)}, nil
}
func (s *PeerSet) Open(ctx context.Context, config PathConfig) (*Path, error) {
	if ctx == nil || (config.Start == nil && config.Prepare == nil) || config.Content == nil || config.Demand > ContentDemand || config.Purpose > v2signal.ThroughputExploration || config.WavePolicy > WaveSinglePerNetwork {
		return nil, ErrConfig
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if config.PeerPathID == (v2signal.PeerPathID{}) {
		if _, err := io.ReadFull(s.config.Random, config.PeerPathID[:]); err != nil {
			return nil, err
		}
	}
	key := pathKey{config.SessionID, config.PeerPathID}
	if _, exists := s.paths[key]; exists || len(s.paths) >= MaximumPaths {
		return nil, ErrConfig
	}
	if config.Demand == BrowseDemand && s.prewarmed[config.SessionID] {
		return nil, ErrPathTerminal
	}
	slot, err := s.slotPoolLocked(config.SessionID).Acquire()
	if err != nil {
		return nil, err
	}
	if config.Demand == BrowseDemand {
		if config.Native != nil && !config.Native.ClaimPrewarm([16]byte(config.SessionID)) {
			slot.Close()
			return nil, ErrPathTerminal
		}
		s.prewarmed[config.SessionID] = true
	}
	child, cancel := context.WithCancel(ctx)
	if config.Purpose == v2signal.ThroughputExploration {
		// Isolate optional throughput probes from the shared recovery budget;
		// single-attempt exit and non-restart behavior are governed by Purpose.
		config.Budget = NewBudget(s.config.Clock.Now())
	}
	var supply *transferlanes.RouteSupply
	if laneSet := config.Content.LaneSet(); laneSet != nil {
		supply, err = laneSet.ExpectRoute(transferlanes.RouteDirect)
		if err != nil {
			cancel()
			slot.Close()
			return nil, err
		}
	}
	s.sequence++
	path := &Path{sequence: s.sequence, owner: s, config: config, key: key, ctx: child, cancel: cancel, slot: slot, supply: supply,
		resourceChanges: make(chan struct{}, 1), demand: config.Demand, wake: make(chan struct{}, 1), done: make(chan struct{}), ready: make(chan struct{})}
	s.paths[key] = path
	go path.run()
	return path, nil
}

type hintWatermark struct {
	seen    uint64
	settled uint64
}

func (w *hintWatermark) mark() { w.seen++ }
func (w *hintWatermark) markAtLeast(version uint64) {
	if version > w.seen {
		w.seen = version
	}
}
func (w *hintWatermark) clear() { w.settled = w.seen }
func (w *hintWatermark) settleUpTo(version uint64) {
	if version > w.settled {
		w.settled = min(version, w.seen)
	}
}
func (w hintWatermark) pending() bool { return w.seen > w.settled }

type hintSnapshot struct {
	localNetwork       uint64
	localMapping       uint64
	remoteMapping      uint64
	networkOpportunity uint64
}

// connectivityHints tracks unread connectivity notices with monotonic
// watermarks so each notice can wake recovery once without letting stale hints
// bypass retry backoff, MappingOpportunityDelay, or RefillWindow across
// consecutive Prepare/Start failures. localNetwork tracks NetworkGenerationID;
// the other watermarks track monotonic observation counts.
type connectivityHints struct {
	localNetwork  hintWatermark
	localMapping  hintWatermark
	remoteMapping hintWatermark
	// New exits on either peer can wake recovery without replacing local ports.
	networkOpportunity hintWatermark
}

func (h *connectivityHints) recordLocalNetwork(generation uint64) {
	h.localNetwork.markAtLeast(generation)
	// A local network switch retires prior-generation sockets and gateway
	// leases, so any unread local mapping from the previous generation is obsolete.
	h.localMapping.clear()
}

func (h *connectivityHints) recordLocalMapping() {
	h.localMapping.mark()
}

func (h *connectivityHints) recordRemoteNetwork() {
	h.networkOpportunity.mark()
	// Match nativepeer.mergeChange: a remote network switch supersedes any
	// unread mapping notice from the remote's previous network.
	h.remoteMapping.clear()
}

func (h *connectivityHints) recordRemoteMapping() {
	h.remoteMapping.mark()
}

func (h *connectivityHints) clear() {
	h.localNetwork.clear()
	h.localMapping.clear()
	h.remoteMapping.clear()
	h.networkOpportunity.clear()
}

func (h connectivityHints) snapshot() hintSnapshot {
	return hintSnapshot{
		localNetwork:       h.localNetwork.seen,
		localMapping:       h.localMapping.seen,
		remoteMapping:      h.remoteMapping.seen,
		networkOpportunity: h.networkOpportunity.seen,
	}
}

// settleUpTo consumes hints already observed before a failed Prepare or Start
// attempt began, leaving newer notices arriving during the attempt pending.
func (h *connectivityHints) settleUpTo(snapshot hintSnapshot) {
	h.localNetwork.settleUpTo(snapshot.localNetwork)
	h.localMapping.settleUpTo(snapshot.localMapping)
	h.remoteMapping.settleUpTo(snapshot.remoteMapping)
	h.networkOpportunity.settleUpTo(snapshot.networkOpportunity)
}

// settleStarted clears hints already covered by a newly started attempt.
// A stale-generation attempt is immediately interrupted at admission entry,
// so it settles neither localNetwork nor pre-start remote/mapping hints.
func (h *connectivityHints) settleStarted(preStart hintSnapshot, activeGen, replacedGen uint64) {
	if activeGen < replacedGen {
		return
	}
	h.localNetwork.settleUpTo(max(activeGen, preStart.localNetwork))
	h.localMapping.settleUpTo(preStart.localMapping)
	h.remoteMapping.settleUpTo(preStart.remoteMapping)
	h.networkOpportunity.settleUpTo(preStart.networkOpportunity)
}

func (h connectivityHints) mappingReady() bool {
	return h.localMapping.pending() || h.remoteMapping.pending()
}

func (h connectivityHints) networkChanged() bool {
	return h.localNetwork.pending() || h.networkOpportunity.pending()
}

func (h connectivityHints) any() bool {
	return h.mappingReady() || h.networkChanged()
}

type Path struct {
	sequence uint64
	// networkGeneration tracks the highest observed local network generation
	// monotonically (including installed leases and mapping notices).
	networkGeneration uint64
	// replacedGeneration advances only on LocalNetworkChanged or a replacement
	// lease installed by Start; mapping notices alone cannot interrupt an
	// attempt or rotate its wave.
	replacedGeneration uint64
	// activeGeneration binds the currently executing attempt/lane to its
	// baseline local network generation for factual interruption checks.
	activeGeneration uint64
	// contentRestartLane scopes content-stall recovery to one admitted lane
	// and is cleared with p.lane when supervision ends.
	contentRestartLane session.LaneIdentity
	hints              connectivityHints
	supply             *transferlanes.RouteSupply
	resourceActive     bool
	// resourceVersion monotonically versions effective mapping-demand changes
	// and explicit hold refreshes so maintainResources can deduplicate stale
	// startup or refresh notifications without losing concurrent transitions.
	resourceVersion uint64
	retired         bool
	closing         bool
	resourceChanges chan struct{}
	owner           *PeerSet
	config          PathConfig
	key             pathKey
	ctx             context.Context
	cancel          context.CancelFunc
	nativeMu        sync.Mutex
	mu              sync.Mutex
	demand          Demand
	slot            *peerslot.Lease
	binding         v2signal.Binding
	lane            session.LaneIdentity
	laneDone        <-chan struct{}
	result          Result
	wake            chan struct{}
	done, ready     chan struct{}
	readyOnce       sync.Once
}

func (p *Path) SetDemand(demand Demand) error {
	if demand > ContentDemand {
		return ErrConfig
	}
	p.mu.Lock()
	if demand == NoDemand {
		if p.closing {
			p.mu.Unlock()
			return nil
		}
		p.demand = NoDemand
		p.closing = true
		p.mu.Unlock()
		if p.cancel != nil {
			p.cancel()
		}
		p.signalWake()
		return nil
	}
	if p.closing || p.retired || (p.ctx != nil && p.ctx.Err() != nil) {
		p.mu.Unlock()
		return ErrPathTerminal
	}
	before := p.mappingDemandLocked()
	p.demand = demand
	changed := before != p.mappingDemandLocked()
	if changed {
		p.resourceVersion++
	}
	p.mu.Unlock()
	if changed {
		// Route native demand updates through maintainResources so every Native.SetDemand
		// strictly happens-before closeResources calls Native.ClosePath.
		p.signalResourceChange()
	}
	p.signalWake()
	return nil
}
func (p *Path) currentDemand() Demand  { p.mu.Lock(); defer p.mu.Unlock(); return p.demand }
func (p *Path) Ready() <-chan struct{} { return p.ready }
func (p *Path) Done() <-chan struct{}  { return p.done }
func (p *Path) Lane() (session.LaneIdentity, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lane.ID == 0 || p.laneDone == nil {
		return session.LaneIdentity{}, false
	}
	if signalled(p.laneDone) {
		return session.LaneIdentity{}, false
	}
	return p.lane, true
}
func (p *Path) Result() Result { p.mu.Lock(); defer p.mu.Unlock(); return p.result }
func (p *Path) Err() error     { return p.Result().Cause }
func (p *Path) Close() error   { p.cancel(); <-p.done; return p.Err() }
func (p *Path) finishLocked(result Result) {
	p.closing = true
	p.result = result
}
func (p *Path) finish(result Result) {
	p.mu.Lock()
	p.finishLocked(result)
	p.mu.Unlock()
}
func (p *Path) signalWake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}
func (p *Path) signalResourceChange() {
	select {
	case p.resourceChanges <- struct{}{}:
	default:
	}
}
func (p *Path) drainResourceChange() {
	select {
	case <-p.resourceChanges:
	default:
	}
}

type waitReason uint8

const (
	waitForBudget waitReason = iota
	waitForNextWave
	waitForConnectivity
)

type waitDisposition uint8

const (
	waitSleep waitDisposition = iota
	waitWake
	waitStop
)

func (p *Path) canWakeWaitLocked(reason waitReason) bool {
	switch reason {
	case waitForConnectivity:
		return p.hints.any()
	case waitForNextWave:
		return p.hints.networkChanged()
	default:
		return false
	}
}

func (p *Path) pollWait(reason waitReason) waitDisposition {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil || p.demand == NoDemand {
		return waitStop
	}
	if p.retired || p.canWakeWaitLocked(reason) {
		return waitWake
	}
	return waitSleep
}

// Mapping notices only accelerate retries within the active wave.
// Local and remote network changes may also wake a spent wave's inter-wave sleep,
// while never advancing token-bucket refills or overriding backpressure.
// Entry polling keeps wait level-triggered even when an earlier phase
// (such as awaitAttemptAdmission) already drained p.wake.
func (p *Path) wait(delay time.Duration, reason waitReason) bool {
	switch p.pollWait(reason) {
	case waitStop:
		return false
	case waitWake:
		return true
	}
	timer := p.owner.config.Clock.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return false
		case <-p.wake:
			switch p.pollWait(reason) {
			case waitStop:
				return false
			case waitWake:
				return true
			}
		case <-timer.C():
			return true
		}
	}
}

func (s *PeerSet) slotPoolLocked(id protocolsession.ProtocolSessionID) *peerslot.Pool {
	pool := s.slots[id]
	if pool == nil {
		pool = &peerslot.Pool{}
		s.slots[id] = pool
	}
	return pool
}
