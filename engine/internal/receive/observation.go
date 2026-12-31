package receive

import (
	"errors"
	"sync"
	"time"

	"github.com/windshare/windshare/core/diagnostics"

	"github.com/windshare/windshare/connectivity/nativepeer"
	"github.com/windshare/windshare/connectivity/relayset"
	"github.com/windshare/windshare/connectivity/v2peer"
	"github.com/windshare/windshare/core/downloadmetrics"
	"github.com/windshare/windshare/core/observationstream"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/transfer"
	transferfault "github.com/windshare/windshare/core/transfer/fault"
	transferlanes "github.com/windshare/windshare/core/transfer/lanes"
	"github.com/windshare/windshare/core/transfer/receivecontract"
	"github.com/windshare/windshare/engine/internal/task"
	v2 "github.com/windshare/windshare/relay/protocol/v2"
	"github.com/windshare/windshare/transport/relayv2"
	wsrtc "github.com/windshare/windshare/transport/webrtc"
)

const protocolObservationCapacity observationstream.Capacity = 256

type observedSource struct {
	complete func() uint64
	done     <-chan struct{}
	kind     ObservationSource
}
type observationState struct {
	control             task.Control
	detailed            bool
	metrics             *downloadmetrics.Metrics
	mu                  sync.Mutex
	sources             []observedSource
	relays              map[v2.RelayIdentity]observedSource
	protocol            observationstream.Producer[sessionobs.ProtocolObservation]
	failure             error
	failureFault        transferfault.Fault
	localFailure        LocalFailure
	failureCode         FailureCode
	destination         string
	outputCleanupError  error
	runtimeCleanupError error
}
type getObservation struct {
	*observationState
	session protocolsession.ProtocolSessionID
	paths   *receiverContentPaths
	tracker *Tracker
}

func newObservation(control task.Control, detailed bool, metrics *downloadmetrics.Metrics) getObservation {
	o := getObservation{observationState: &observationState{control: control, detailed: detailed, metrics: metrics}}
	if detailed {
		producer, consumer, _ := observationstream.New[sessionobs.ProtocolObservation](protocolObservationCapacity)
		o.protocol = producer
		o.register(ObservationProtocol, func() uint64 { return producer.Complete().CapacityDropped }, drain(consumer, func(v sessionobs.ProtocolObservation) { o.control.Diagnostics.Record(v) }))
	}
	return o
}
func (o getObservation) emit(e task.Event) bool {
	if source, ok := e.(diagnostics.Source); ok {
		return o.observationState != nil && o.control.Diagnostics.Record(source)
	}
	return o.observationState != nil && o.control.Emit != nil && o.control.Emit(e)
}
func drain[T any](values <-chan T, emit func(T)) <-chan struct{} {
	done := make(chan struct{})
	if values == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		for v := range values {
			emit(v)
		}
	}()
	return done
}
func (o getObservation) register(kind ObservationSource, complete func() uint64, done <-chan struct{}) {
	o.mu.Lock()
	o.sources = append(o.sources, observedSource{complete: complete, done: done, kind: kind})
	o.mu.Unlock()
}

// All source owners have stopped before this cut. Readers only forward into
// the task's bounded queue, so a detached client cannot delay producer joining.
func (o getObservation) completeGeneration() {
	o.mu.Lock()
	var settled, retained []observedSource
	for _, source := range o.sources {
		if source.kind == ObservationNative || source.kind == ObservationProtocol {
			retained = append(retained, source)
		} else {
			settled = append(settled, source)
		}
	}
	o.sources = retained
	for _, source := range o.relays {
		settled = append(settled, source)
	}
	o.relays = nil
	o.mu.Unlock()
	for _, source := range settled {
		loss := source.complete()
		<-source.done
		o.recordLoss(source.kind, loss)
	}
}
func (o getObservation) complete() {
	o.mu.Lock()
	sources := o.sources
	for _, source := range o.relays {
		sources = append(sources, source)
	}
	o.relays = nil
	o.sources = nil
	o.mu.Unlock()
	for _, source := range sources {
		loss := source.complete()
		<-source.done
		o.recordLoss(source.kind, loss)
	}
}
func (o getObservation) fail(code stepOutcome, cause error) stepOutcome {
	o.mu.Lock()
	o.failureFault = transferfault.Fault{}
	o.localFailure = LocalFailureNone
	o.failureCode = 0
	o.destination = ""
	o.failure = cause
	o.mu.Unlock()
	return code
}
func (o getObservation) failDestination(code stepOutcome, destination string, cause error) stepOutcome {
	o.mu.Lock()
	o.failureFault = transferfault.Fault{}
	o.localFailure = LocalFailureNone
	o.failureCode = 0
	o.destination = destination
	o.failure = cause
	o.mu.Unlock()
	return code
}
func (o getObservation) failLocal(code stepOutcome, local LocalFailure, cause error) stepOutcome {
	o.mu.Lock()
	o.failureFault = transferfault.Fault{}
	o.localFailure = local
	o.failureCode = 0
	o.destination = ""
	o.failure = cause
	o.mu.Unlock()
	return code
}
func (o getObservation) failCode(code stepOutcome, failure FailureCode, cause error) stepOutcome {
	o.mu.Lock()
	o.failureFault = transferfault.Fault{}
	o.localFailure = LocalFailureNone
	o.failureCode = failure
	o.destination = ""
	o.failure = cause
	o.mu.Unlock()
	return code
}
func (o getObservation) failFault(code stepOutcome, fault transferfault.Fault, cause error) stepOutcome {
	o.mu.Lock()
	o.failureFault = fault
	o.localFailure = LocalFailureNone
	o.failureCode = 0
	o.destination = ""
	o.failure = cause
	o.mu.Unlock()
	return code
}
func (o getObservation) warning(cause error) {
	if cause != nil {
		o.emit(Warning{Cause: cause})
	}
}
func (o getObservation) warningCode(code FailureCode)      { o.emit(Warning{Code: code}) }
func (o getObservation) relayConnected(v v2.RelayEndpoint) { o.emit(RelayConnected{Endpoint: v}) }
func (o getObservation) receiverRecovery(v relayset.ReceiverRecoveryObservation) {
	o.emit(RecoveryObserved{Value: v})
	// During replacement there is no live protocol session. Refresh the
	// queryable wait reason independently of the bounded observation queue.
	if o.observationState != nil && v.ProtocolSessionID == ([16]byte{}) && v.ConnectionGeneration > 0 {
		switch v.Phase {
		case relayset.ReceiverRecoveryWaiting, relayset.ReceiverRecoveryRetrying, relayset.ReceiverRecoveryTerminal:
			o.control.NotifyStateChanged()
		}
	}
}
func (o getObservation) protocolObservations() observationstream.Producer[sessionobs.ProtocolObservation] {
	return o.protocol
}
func (o getObservation) relayObservationCapacity() int {
	if o.detailed {
		return relayv2.DefaultLifecycleObservationCapacity
	}
	return 0
}
func (o getObservation) laneSettlementObservationCapacity() transferlanes.SettlementObservationCapacity {
	if o.detailed {
		return transferlanes.DefaultSettlementObservationCapacity
	}
	return 0
}
func (o getObservation) progress(now time.Time, operation receivecontract.OperationID, job transfer.TransferJobID, v transfer.ReceiveProgressSnapshot, forceNotify bool) {
	value := ProgressObserved{Operation: operation, Job: job, Value: v}
	if o.metrics != nil {
		value.Connectivity = o.metrics.Snapshot(false)
	}
	if o.tracker != nil {
		o.tracker.UpdateProgress(now, v, value.Connectivity, forceNotify)
	}
	o.emit(value)
}
func (o getObservation) contentPath(path ContentPath) {
	if o.tracker != nil {
		o.tracker.SetContentPath(path)
	}
	o.emit(ContentPathObserved{Path: path})
}
func (o getObservation) fallback(code FailureCode) { o.emit(FallbackObserved{Code: code}) }
func (o getObservation) laneAdopted(session protocolsession.ProtocolSessionID, lane session.LaneIdentity) {
	o.emit(LaneAdopted{Session: session, Lane: lane})
}
func (o getObservation) registerNative(native *nativepeer.NativePeerConnectivity) {
	if !o.detailed {
		return
	}
	o.register(ObservationNative, func() uint64 { return native.CompleteObservations().CapacityDropped }, drain(native.Observations(), func(v nativepeer.Observation) { o.control.Diagnostics.Record(v) }))
}

type relayObservationSource interface {
	Endpoint() v2.RelayEndpoint
	LifecycleTrace() <-chan relayv2.LifecycleTrace
	CompleteObservations() relayv2.LifecycleObservationCompletion
}

func (o getObservation) registerRelayConnection(c relayObservationSource) {
	if !o.detailed {
		return
	}
	source := observedSource{kind: ObservationRelay, complete: func() uint64 { return c.CompleteObservations().Loss.CapacityDropped }, done: drain(c.LifecycleTrace(), func(v relayv2.LifecycleTrace) { o.control.Diagnostics.Record(v) })}
	o.mu.Lock()
	if o.relays == nil {
		o.relays = make(map[v2.RelayIdentity]observedSource)
	}
	previous, exists := o.relays[c.Endpoint().Identity]
	o.relays[c.Endpoint().Identity] = source
	o.mu.Unlock()
	if exists {
		loss := previous.complete()
		<-previous.done
		o.recordLoss(ObservationRelay, loss)
	}
}
func (o getObservation) registerLaneSet(lanes *transferlanes.Set) {
	if !o.detailed {
		return
	}
	o.register(ObservationLane, func() uint64 { return lanes.CompleteObservations().Loss.CapacityDropped }, drain(lanes.SettlementObservations(), func(v transferlanes.SettlementSummary) { o.control.Diagnostics.Record(v) }))
}
func (o getObservation) registerWebRTC(channel *wsrtc.Channel) {
	if !o.detailed {
		return
	}
	o.register(ObservationWebRTC, func() uint64 { return channel.CompleteObservations().Loss.CapacityDropped }, drain(channel.LifecycleTrace(), func(v wsrtc.LifecycleTrace) { o.control.Diagnostics.Record(v) }))
}

type receiverObservationCompleter interface {
	ReceiverTerminationObservations() <-chan v2peer.ReceiverTerminationTrace
	PeerDiagnostics() <-chan v2peer.PeerDiagnosticObservation
	CompleteObservations() v2peer.ReceiverObservationCompletion
}

func (o getObservation) registerReceiverFactory(source receiverObservationCompleter, stop *receiverLocalStop) {
	if !o.detailed {
		return
	}
	terminal := drainWithLocalStop(source.ReceiverTerminationObservations(), stop, o.peerTerminated)
	diagnostic := drain(source.PeerDiagnostics(), func(v v2peer.PeerDiagnosticObservation) { o.control.Diagnostics.Record(v) })
	var completion v2peer.ReceiverObservationCompletion
	o.register(ObservationPeerTermination, func() uint64 {
		completion = source.CompleteObservations()
		return completion.Terminations.Loss.CapacityDropped
	}, terminal)
	o.register(ObservationPeerDiagnostic, func() uint64 { return completion.Diagnostics.Loss.Total() }, diagnostic)
}

func drainWithLocalStop(
	values <-chan v2peer.ReceiverTerminationTrace,
	stop *receiverLocalStop,
	emit func(v2peer.ReceiverTerminationTrace, ReceiverLocalStopReason),
) <-chan struct{} {
	done := make(chan struct{})
	if values == nil {
		close(done)
		return done
	}
	flushReq := make(chan chan struct{})
	stop.setBeforeRecord(func() {
		ack := make(chan struct{})
		select {
		case flushReq <- ack:
			<-ack
		case <-done:
		}
	})
	go func() {
		defer close(done)
		for {
			select {
			case v, ok := <-values:
				if !ok {
					return
				}
				emit(v, stop.snapshot())
			case ack := <-flushReq:
				for draining := true; draining; {
					select {
					case v, ok := <-values:
						if !ok {
							close(ack)
							return
						}
						emit(v, stop.snapshot())
					default:
						draining = false
					}
				}
				close(ack)
			}
		}
	}()
	return done
}

func (o getObservation) admission(decision receiverAdmissionDecision) {
	event := AdmissionObserved{Session: o.session, Trigger: decision.Trigger, TerminalOwner: decision.TerminalOwner, Cause: decision.Cause}
	if o.paths != nil {
		event.Operation, event.Job = o.paths.transferIdentity()
	}
	o.emit(event)
}

func (o getObservation) failureSnapshot() Failure {
	o.mu.Lock()
	defer o.mu.Unlock()
	return Failure{
		Fault:       o.failureFault,
		Local:       o.localFailure,
		Code:        o.failureCode,
		Destination: o.destination,
		Cause:       o.failure,
	}
}
func (o getObservation) recordOutputCleanup(cause error) {
	if cause == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.outputCleanupError = errors.Join(o.outputCleanupError, cause)
}
func (o getObservation) recordRuntimeCleanup(cause error) {
	if cause == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.runtimeCleanupError = errors.Join(o.runtimeCleanupError, cause)
}
func (o getObservation) cleanupFailures() cleanupErrors {
	o.mu.Lock()
	defer o.mu.Unlock()
	return cleanupErrors{
		output:  o.outputCleanupError,
		runtime: o.runtimeCleanupError,
	}
}
func (o getObservation) recordLoss(source ObservationSource, count uint64) {
	o.control.Diagnostics.Lost(string(source), count)
}

func (o getObservation) relayContentClaimed(trigger receiverAdmissionTrigger) {
	event := RelayContentClaimed{Session: o.session, Trigger: trigger}
	if o.paths != nil {
		event.Operation, event.Job = o.paths.transferIdentity()
	}
	o.emit(event)
}
