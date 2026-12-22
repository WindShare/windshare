package receive

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/connectivity/v2peer/peerset"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/core/session"
	receiversession "github.com/windshare/windshare/core/session/receiversession"
	"github.com/windshare/windshare/core/transfer"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/receivecontract"
)

var ErrInvalidConnectivityPolicy = errors.New("invalid connectivity policy")

// ConnectivityPolicy owns both peer-attempt requirements and application-relay
// content admission. Keeping those decisions together prevents a mode from
// accidentally admitting the content path it promises to exclude.
type ConnectivityPolicy uint8

const (
	ConnectivityAuto ConnectivityPolicy = iota + 1
	ConnectivityRelayOnly
	ConnectivityP2POnly
)

func ParseConnectivityPolicy(value string) (ConnectivityPolicy, error) {
	switch value {
	case "auto":
		return ConnectivityAuto, nil
	case "relay-only":
		return ConnectivityRelayOnly, nil
	case "p2p-only":
		return ConnectivityP2POnly, nil
	default:
		return 0, fmt.Errorf(
			"%w %q; want auto, relay-only, or p2p-only",
			ErrInvalidConnectivityPolicy,
			value,
		)
	}
}

func (policy ConnectivityPolicy) String() string {
	switch policy {
	case ConnectivityAuto:
		return "auto"
	case ConnectivityRelayOnly:
		return "relay-only"
	case ConnectivityP2POnly:
		return "p2p-only"
	default:
		return "invalid"
	}
}

type receiverPeerRequirement uint8

const (
	receiverPeerDisabled receiverPeerRequirement = iota + 1
	receiverPeerPreferred
	receiverPeerRequired
)

type receiverConnectivityPlan struct {
	peer         receiverPeerRequirement
	relayTrigger receiverAdmissionTrigger
}

func (plan receiverConnectivityPlan) allowsRelay() bool {
	return plan.relayTrigger != ""
}

func (plan receiverConnectivityPlan) valid() bool {
	return plan == (receiverConnectivityPlan{
		peer: receiverPeerPreferred, relayTrigger: receiverAdmissionTriggerAuto,
	}) || plan == (receiverConnectivityPlan{
		peer: receiverPeerDisabled, relayTrigger: receiverAdmissionTriggerRelayOnly,
	}) || plan == (receiverConnectivityPlan{
		peer: receiverPeerRequired,
	})
}

func (policy ConnectivityPolicy) receiverPlan() (receiverConnectivityPlan, error) {
	switch policy {
	case ConnectivityAuto:
		return receiverConnectivityPlan{
			peer: receiverPeerPreferred, relayTrigger: receiverAdmissionTriggerAuto,
		}, nil
	case ConnectivityRelayOnly:
		return receiverConnectivityPlan{
			peer: receiverPeerDisabled, relayTrigger: receiverAdmissionTriggerRelayOnly,
		}, nil
	case ConnectivityP2POnly:
		return receiverConnectivityPlan{
			peer: receiverPeerRequired,
		}, nil
	default:
		return receiverConnectivityPlan{}, ErrInvalidConnectivityPolicy
	}
}

func recordReceiverAdmissionDecision(
	decision receiverAdmissionDecision,
	runtime receiverRuntimeCloser,
	observation getObservation,
	localStop *receiverLocalStop,
) {
	observation.admission(decision)
	if decision.Cause == nil {
		return
	}
	switch decision.TerminalOwner {
	case receiverAdmissionTerminalResumeFailed:
		observation.warning(decision.Cause)
	case receiverAdmissionTerminalP2PUnavailable:
		observation.warningCode(FailurePeerStopped)
	default:
		return
	}
	if runtime != nil {
		localStop.record(ReceiverLocalStopOutputAdmission)
		runtime.Close()
	}
}

// receiverContentPaths projects recent useful delivery separately from admitted
// connectivity. A ready candidate pair is never evidence of parallel content.
const receiverContentActivityWindow = 2 * time.Second

type receiverContentPaths struct {
	mu                 sync.Mutex
	observation        getObservation
	direct             bool
	relay              bool
	published          ContentPath
	directAdmitted     bool
	hadDirectTraffic   bool
	relayUsefulBytes   uint64
	fallbackPending    bool
	fallbackRelayBytes uint64
	operation          receivecontract.OperationID
	job                transfer.TransferJobID
}

func newReceiverContentPaths(observation getObservation) *receiverContentPaths {
	return &receiverContentPaths{observation: observation}
}

// resetGeneration clears per-generation lane state before a replacement
// session publishes content activity, while retaining the last published path
// and transfer identity so unchanged paths do not duplicate status output.
func (paths *receiverContentPaths) resetGeneration() {
	if paths == nil {
		return
	}
	paths.mu.Lock()
	paths.direct = false
	paths.relay = false
	paths.directAdmitted = false
	paths.hadDirectTraffic = false
	paths.relayUsefulBytes = 0
	paths.fallbackPending = false
	paths.fallbackRelayBytes = 0
	paths.mu.Unlock()
}

func (paths *receiverContentPaths) observeContent(activity []transferlanes.ContentActivity, now time.Time) {
	if paths == nil {
		return
	}
	paths.mu.Lock()
	defer paths.mu.Unlock()
	wasAdmitted := paths.directAdmitted
	prevRelayBytes := paths.relayUsefulBytes
	paths.directAdmitted = false
	paths.direct = false
	paths.relay = false
	var relayUsefulBytes uint64
	for _, entry := range activity {
		admitted := entry.AdmittedLanes > 0
		active := admitted && entry.UsefulBytes > 0 && !entry.LastUsefulAt.IsZero() && now.Sub(entry.LastUsefulAt) <= receiverContentActivityWindow
		switch entry.Route {
		case transferlanes.RouteDirect:
			paths.directAdmitted = paths.directAdmitted || admitted
			paths.hadDirectTraffic = paths.hadDirectTraffic || entry.UsefulBytes > 0
			if active {
				paths.direct = true
			}
		case transferlanes.RouteRelay, transferlanes.RouteTURN:
			relayUsefulBytes = saturatingAddUint64(relayUsefulBytes, entry.UsefulBytes)
			if active {
				paths.relay = true
			}
		}
	}
	paths.relayUsefulBytes = relayUsefulBytes
	// Disarm fallbackPending whenever a direct lane is admitted again so a
	// transient outage of every route cannot later claim WebRTC is unavailable
	// while direct traffic is healthy.
	if paths.directAdmitted {
		paths.fallbackPending = false
	} else if wasAdmitted && paths.hadDirectTraffic {
		paths.fallbackPending = true
		paths.fallbackRelayBytes = prevRelayBytes
	}
	// Require both an active admitted relay/TURN route and new delivered relay
	// bytes past the pre-loss watermark so retired routes or staggered teardown
	// without SessionTerminal cannot turn pre-drop relay history into a fallback.
	if paths.fallbackPending && paths.relay && relayUsefulBytes > paths.fallbackRelayBytes {
		paths.fallbackPending = false
		paths.observation.fallback(FailurePeerStopped)
	}
	if path, changed := paths.changedPathLocked(); changed {
		paths.observation.contentPath(path)
	}
}

func saturatingAddUint64(a, b uint64) uint64 {
	if b > ^uint64(0)-a {
		return ^uint64(0)
	}
	return a + b
}
func (paths *receiverContentPaths) changedPathLocked() (ContentPath, bool) {
	var current ContentPath
	switch {
	case paths.direct && paths.relay:
		current = ContentPathDirectAndRelay
	case paths.direct:
		current = ContentPathDirect
	case paths.relay:
		current = ContentPathRelay
	default:
		return 0, false
	}
	if current == paths.published {
		return current, false
	}
	paths.published = current
	return current, true
}

func beginReceiverConnectivity(
	plan receiverConnectivityPlan,
	startPeer func() *activeReceiverPeer,
	admitRelay func() error,
) (*activeReceiverPeer, error) {
	if !plan.valid() {
		return nil, ErrInvalidConnectivityPolicy
	}
	// Content may use the authenticated relay as soon as output authority is
	// ready. Peer discovery and file size never delay that first usable path.
	var peer *activeReceiverPeer
	switch plan.peer {
	case receiverPeerPreferred:
		if err := admitRelay(); err != nil {
			return nil, err
		}
		peer = startPeer()
	case receiverPeerDisabled:
		if err := admitRelay(); err != nil {
			return nil, err
		}
	case receiverPeerRequired:
		peer = startPeer()
		if peer == nil {
			return nil, errReceiverP2PPathUnavailable
		}
	default:
		return nil, ErrInvalidConnectivityPolicy
	}
	return peer, nil
}

type receiverPeerAttempt interface {
	Ready() <-chan struct{}
	Done() <-chan struct{}
	Lane() (session.LaneIdentity, bool)
	Err() error
	Outcome() receiverPeerMonitorOutcome
	Close() error
}

type receiverPeerDisposition uint8

const (
	receiverPeerFallbackAllowed receiverPeerDisposition = iota + 1
	receiverPeerSessionUnavailable
	receiverPeerSessionUnsafe
	receiverPeerLocalStop
)

type receiverPeerMonitorOutcome struct {
	disposition          receiverPeerDisposition
	retainedCause        error
	diagnosticsTruncated bool
}

type receiverPeerStarter interface {
	Start(
		context.Context,
		*receiversession.Runtime,
	) (receiverPeerAttempt, error)
}

type receiverPeerOptions struct {
	budget *peerset.Budget
	native *nativepeer.NativePeerConnectivity
	demand peerset.Demand
}

type receiverPeerFactoryAdapter struct {
	trace      diagnostics.Sink
	options    receiverPeerOptions
	factory    *v2peer.ReceiverFactory
	wavePolicy peerset.WavePolicy
}

func (adapter receiverPeerFactoryAdapter) Start(
	ctx context.Context,
	runtime *receiversession.Runtime,
) (receiverPeerAttempt, error) {
	signaling, err := v2peer.NewRuntimeReceiverSignaling(runtime)
	if err != nil {
		return nil, err
	}
	return adapter.startPeerSet(ctx, signaling, runtime)
}

func (adapter receiverPeerFactoryAdapter) ReceiverTerminationObservations() <-chan v2peer.ReceiverTerminationTrace {
	return adapter.factory.ReceiverTerminationObservations()
}

func (adapter receiverPeerFactoryAdapter) PeerDiagnostics() <-chan v2peer.PeerDiagnosticObservation {
	return adapter.factory.PeerDiagnostics()
}

func (adapter receiverPeerFactoryAdapter) CompleteObservations() v2peer.ReceiverObservationCompletion {
	return adapter.factory.CompleteObservations()
}

type receiverRuntimeCloser interface{ Close() }

type receiverLocalStop struct {
	recordMu     sync.Mutex
	mu           sync.Mutex
	reason       ReceiverLocalStopReason
	beforeRecord func()
}

func (stop *receiverLocalStop) setBeforeRecord(fn func()) {
	if stop == nil {
		return
	}
	stop.mu.Lock()
	stop.beforeRecord = fn
	stop.mu.Unlock()
}

func (stop *receiverLocalStop) record(reason ReceiverLocalStopReason) {
	if stop == nil || reason == ReceiverLocalStopNone {
		return
	}
	stop.recordMu.Lock()
	defer stop.recordMu.Unlock()
	stop.mu.Lock()
	if stop.reason != 0 {
		stop.mu.Unlock()
		return
	}
	before := stop.beforeRecord
	stop.mu.Unlock()
	if before != nil {
		// Drain peer terminations already buffered before latching the stop
		// reason so prior failures (such as the peer loss that triggers
		// p2p-only shutdown) are not retroactively tagged with local_stop_reason.
		before()
	}
	stop.mu.Lock()
	if stop.reason == 0 {
		stop.reason = reason
	}
	stop.mu.Unlock()
}

func (stop *receiverLocalStop) snapshot() ReceiverLocalStopReason {
	if stop == nil {
		return ReceiverLocalStopNone
	}
	stop.mu.Lock()
	defer stop.mu.Unlock()
	if stop.reason == 0 {
		return ReceiverLocalStopNone
	}
	return stop.reason
}

type receiverPeerSetupPhase string

const (
	receiverPeerSetupFactory   receiverPeerSetupPhase = "factory"
	receiverPeerSetupSignaling receiverPeerSetupPhase = "signaling"
	receiverPeerSetupStart     receiverPeerSetupPhase = "start"
)

type activeReceiverPeer struct {
	attempt   receiverPeerAttempt
	done      <-chan struct{}
	localStop *receiverLocalStop
	once      sync.Once
}

func (peer *activeReceiverPeer) Close() {
	peer.CloseWithReason(ReceiverLocalStopCaller)
}

func (peer *activeReceiverPeer) SetDemand(demand peerset.Demand) {
	if peer == nil {
		return
	}
	if owner, ok := peer.attempt.(interface{ SetDemand(peerset.Demand) error }); ok {
		_ = owner.SetDemand(demand)
	}
}

func (peer *activeReceiverPeer) CloseWithReason(reason ReceiverLocalStopReason) {
	if peer == nil {
		return
	}
	peer.once.Do(func() {
		peer.localStop.record(reason)
		_ = peer.attempt.Close()
		<-peer.done
	})
}

func (a *runner) startReceiverPeer(
	ctx context.Context,
	runtime *receiversession.Runtime,
	observation getObservation,
	observe func(receiverPeerSignal),
	localStop *receiverLocalStop,
	requirement receiverPeerRequirement,
	options ...receiverPeerOptions,
) *activeReceiverPeer {
	wavePolicy := peerset.WaveRetryContinuous
	if requirement == receiverPeerRequired {
		wavePolicy = peerset.WaveSinglePerNetwork
	}
	starter, err := a.newReceiverPeerStarter(observation, localStop, wavePolicy, options...)
	if adapter, ok := starter.(receiverPeerFactoryAdapter); ok && len(options) > 0 {
		adapter.options = options[0]
		starter = adapter
	}
	if err != nil || starter == nil {
		observation.warningCode(receiverPeerSetupFailureCode(receiverPeerSetupFactory))
		notifyReceiverPeer(observe, receiverPeerFailed)
		return nil
	}
	attempt, err := starter.Start(standardCancellationContext(ctx), runtime)
	if err != nil || attempt == nil {
		observation.warningCode(receiverPeerSetupFailureCode(receiverPeerSetupStart))
		notifyReceiverPeer(observe, receiverPeerFailed)
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.monitorReceiverPeer(
			attempt, runtime, runtime.ProtocolSessionID(), observation, observe,
		)
	}()
	return &activeReceiverPeer{attempt: attempt, done: done, localStop: localStop}
}

// standardCancellationContext forwards parent lifetime, deadline, and values
// without leaking task-internal cancel causes (such as task.ErrCancelled) into
// connectivity layers whose diagnostic classifier only treats standard
// context.Canceled as a benign local stop.
func standardCancellationContext(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return standardCauseContext{
		parent: parent,
		values: context.WithoutCancel(parent),
	}
}

// standardCauseContext shields context.Cause from parent's custom cancel cause
// via context.WithoutCancel's Value filtering without duplicating parent's
// deadline timer or spawning an AfterFunc watcher.
type standardCauseContext struct {
	parent context.Context
	values context.Context
}

func (c standardCauseContext) Deadline() (time.Time, bool)    { return c.parent.Deadline() }
func (c standardCauseContext) Done() <-chan struct{}          { return c.parent.Done() }
func (c standardCauseContext) Err() error                     { return c.parent.Err() }
func (c standardCauseContext) Value(key any) any              { return c.values.Value(key) }
func (c standardCauseContext) AfterFunc(f func()) func() bool { return context.AfterFunc(c.parent, f) }

func receiverPeerSetupFailureCode(phase receiverPeerSetupPhase) FailureCode {
	switch phase {
	case receiverPeerSetupFactory:
		return FailurePeerConfiguration
	case receiverPeerSetupSignaling:
		return FailurePeerSignaling
	default:
		return FailurePeerNegotiation
	}
}

func (a *runner) monitorReceiverPeer(
	attempt receiverPeerAttempt,
	runtime receiverRuntimeCloser,
	session protocolsession.ProtocolSessionID,
	observation getObservation,
	observe func(receiverPeerSignal),
) bool {
	ready := attempt.Ready()
	attached := false
	for {
		select {
		case <-ready:
			attached = true
			ready = nil
			if lane, ok := attempt.Lane(); ok {
				observation.laneAdopted(session, lane)
			}
			notifyReceiverPeer(observe, receiverPeerReady)
		case <-attempt.Done():
			outcome := attempt.Outcome()
			err := outcome.retainedCause
			switch outcome.disposition {
			case receiverPeerSessionUnsafe:
				notifyReceiverPeer(observe, receiverPeerSessionFatal)
				if outcome.diagnosticsTruncated {
					// Truncated diagnostics fail conservative to unexpected rather
					// than letting partial causes claim a specific failure code.
					observation.emit(Warning{Code: FailureUnexpected, Cause: err})
				} else {
					observation.emit(Warning{Code: FailurePeerSessionProtocol, Cause: err})
				}
				runtime.Close()
				return false
			case receiverPeerSessionUnavailable:
				// Runtime closure is owned and reported by transfer settlement
				// (e.g. share stopped or session recovery). Keep user warnings
				// quiet here while preserving full -trace diagnostics.
				notifyReceiverPeer(observe, receiverPeerRuntimeTerminal)
				return false
			case receiverPeerLocalStop:
				return true
			}
			_, laneAttached := attempt.Lane()
			if attached || laneAttached {
				notifyReceiverPeer(observe, receiverPeerDetached)
			} else {
				notifyReceiverPeer(observe, receiverPeerFailed)
			}
			return false
		}
	}
}

func notifyReceiverPeer(observe func(receiverPeerSignal), signal receiverPeerSignal) {
	if observe != nil {
		observe(signal)
	}
}

type receiverPeerSetAdapter struct{ path *peerset.ReceiverSession }

func (adapter receiverPeerSetAdapter) SetDemand(demand peerset.Demand) error {
	return adapter.path.SetDemand(demand)
}

func (a *receiverPeerSetAdapter) Ready() <-chan struct{}             { return a.path.Ready() }
func (a *receiverPeerSetAdapter) Done() <-chan struct{}              { return a.path.Done() }
func (a *receiverPeerSetAdapter) Lane() (session.LaneIdentity, bool) { return a.path.Lane() }
func (a *receiverPeerSetAdapter) Err() error                         { return a.path.Err() }
func (a *receiverPeerSetAdapter) Close() error                       { return a.path.Close() }
func (a *receiverPeerSetAdapter) Outcome() receiverPeerMonitorOutcome {
	return monitorOutcomeFromPeerSetResult(a.path.Result())
}

func monitorOutcomeFromPeerSetResult(result peerset.Result) receiverPeerMonitorOutcome {
	if result.Stopped {
		return receiverPeerMonitorOutcome{
			disposition:   receiverPeerLocalStop,
			retainedCause: result.Cause,
		}
	}
	if attemptOutcome, ok := result.AttemptOutcome(); ok {
		switch attemptOutcome.Disposition() {
		case v2peer.ReceiverDispositionSessionUnavailable:
			return receiverPeerMonitorOutcome{
				disposition:          receiverPeerSessionUnavailable,
				retainedCause:        result.Cause,
				diagnosticsTruncated: attemptOutcome.DiagnosticsTruncated(),
			}
		case v2peer.ReceiverDispositionSessionUnsafe:
			return receiverPeerMonitorOutcome{
				disposition:          receiverPeerSessionUnsafe,
				retainedCause:        result.Cause,
				diagnosticsTruncated: attemptOutcome.DiagnosticsTruncated(),
			}
		}
	}
	if result.Scope == protocolsession.PeerFailureSessionTerminal {
		// Fail closed to SessionUnsafe if a session-terminal result lacks a
		// sealed attempt outcome proving SessionUnavailable.
		return receiverPeerMonitorOutcome{
			disposition:   receiverPeerSessionUnsafe,
			retainedCause: result.Cause,
		}
	}
	return receiverPeerMonitorOutcome{
		disposition:   receiverPeerFallbackAllowed,
		retainedCause: result.Cause,
	}
}
func (adapter receiverPeerFactoryAdapter) startPeerSet(ctx context.Context, signaling v2peer.ReceiverSignaling, lanes peerset.ReceiverLaneSession) (receiverPeerAttempt, error) {
	demand := adapter.options.demand
	if demand == peerset.NoDemand {
		demand = peerset.ContentDemand
	}
	path, err := peerset.OpenReceiverSession(ctx, peerset.Config{Budget: adapter.options.budget}, peerset.ReceiverConfig{Trace: adapter.trace, Factory: adapter.factory, Signaling: signaling, Lanes: lanes, Demand: demand, WavePolicy: adapter.wavePolicy})
	if err != nil {
		return nil, err
	}
	return &receiverPeerSetAdapter{path: path}, nil
}

func (paths *receiverContentPaths) setTransfer(operation receivecontract.OperationID, job transfer.TransferJobID) {
	paths.mu.Lock()
	paths.operation, paths.job = operation, job
	paths.mu.Unlock()
}
func (paths *receiverContentPaths) transferIdentity() (receivecontract.OperationID, transfer.TransferJobID) {
	paths.mu.Lock()
	defer paths.mu.Unlock()
	return paths.operation, paths.job
}
