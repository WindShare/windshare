package sessioncore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/windshare/windshare/core/diagnosticerror"
	"github.com/windshare/windshare/core/session/protocolsession"
)

type TerminationCause uint8

const (
	TerminationGracefulStop TerminationCause = iota + 1
	TerminationForcedClose
	TerminationPeerTerminal
	TerminationPathsExhausted
	TerminationFailed
)

func (cause TerminationCause) valid() bool {
	switch cause {
	case TerminationGracefulStop, TerminationForcedClose, TerminationPeerTerminal,
		TerminationPathsExhausted, TerminationFailed:
		return true
	default:
		return false
	}
}

// Termination records the winning lifecycle cause independently of role-specific
// diagnostics. Later send or cleanup failures cannot rewrite this root.
type Termination struct {
	ProtocolSessionID protocolsession.ProtocolSessionID
	Cause             TerminationCause
	Failure           diagnosticerror.Snapshot
}

type TerminationObserver interface {
	ObserveTermination(Termination)
}

type TerminationObserverFunc func(Termination)

func (observe TerminationObserverFunc) ObserveTermination(event Termination) { observe(event) }

// TerminationClaim retains the winner across an owner's lock boundary. Publishing
// is idempotent and bound to the originating runtime; a zero claim does nothing.
type TerminationClaim struct {
	runtime *Runtime
	cause   TerminationCause
	failure diagnosticerror.Snapshot
}

func (claim TerminationClaim) Publish() {
	runtime := claim.runtime
	if runtime == nil || !runtime.termination.published.CompareAndSwap(false, true) ||
		runtime.terminationObserver == nil {
		return
	}
	event := Termination{ProtocolSessionID: runtime.sessionID, Cause: claim.cause, Failure: claim.failure}
	// Observers run after state transitions and outside owner locks, so diagnostic
	// panics and reentrant stop requests cannot change lifecycle authority.
	func() {
		defer func() { _ = recover() }()
		runtime.terminationObserver.ObserveTermination(event)
	}()
}

type runtimeTerminationArbiter struct {
	mu        sync.Mutex
	claimed   bool
	cause     TerminationCause
	published atomic.Bool
}

func (runtime *Runtime) claimTermination(cause TerminationCause) TerminationClaim {
	if runtime == nil || !cause.valid() {
		return TerminationClaim{}
	}
	arbiter := &runtime.termination
	arbiter.mu.Lock()
	defer arbiter.mu.Unlock()
	if arbiter.claimed {
		return TerminationClaim{}
	}
	arbiter.claimed = true
	arbiter.cause = cause
	return TerminationClaim{runtime: runtime, cause: cause}
}

func (runtime *Runtime) cancelContext() {
	if runtime != nil && runtime.cancelLifecycle != nil {
		runtime.cancelLifecycle()
	}
}

func (runtime *Runtime) terminate(cause TerminationCause) {
	if runtime == nil {
		return
	}
	if cause == TerminationFailed {
		runtime.terminateWithFailure(cause, runtime.Err(), runtimeFailureSourceRuntime)
		return
	}
	claim := runtime.claimTermination(cause)
	runtime.cancelContext()
	claim.Publish()
}

func (runtime *Runtime) terminateRuntimeFailed(err error) {
	runtime.terminateWithFailure(TerminationFailed, err, runtimeFailureSourceRuntime)
}

func (runtime *Runtime) terminateWithFailure(cause TerminationCause, err error, source FailureSource) {
	if runtime == nil {
		return
	}
	claim := runtime.claimTermination(cause)
	if err != nil {
		runtime.RecordError(err)
	}
	// Error inspection and diagnostic consumers must never delay cancellation.
	runtime.cancelContext()
	if claim.runtime != nil && runtime.terminationObserver != nil {
		claim.failure = diagnosticerror.Capture(err, string(source))
	}
	claim.Publish()
}

// terminateOperationsWithFailure commits termination authority, error, and
// lifecycle cancellation before sealing operationTable so concurrent callers
// cannot observe Stopping() or ErrSessionTerminated while Err() or Lifetime()
// is still unset.
func (runtime *Runtime) terminateOperationsWithFailure(
	cause TerminationCause,
	err error,
	source FailureSource,
) error {
	if runtime == nil {
		return nil
	}
	claim := runtime.claimTermination(cause)
	if err != nil {
		runtime.RecordError(err)
	}
	runtime.cancelContext()
	termErr := runtime.operations.TerminateLocal()
	if claim.runtime != nil && runtime.terminationObserver != nil {
		claim.failure = diagnosticerror.Capture(err, string(source))
	}
	claim.Publish()
	return termErr
}

// terminateOperationsIfLive commits a pump-originated terminal cause only while
// runtime lifetime is still open, avoiding teardown noise after Close() while
// still sealing operationTable.
func (runtime *Runtime) terminateOperationsIfLive(
	cause TerminationCause,
	err error,
	source FailureSource,
) error {
	if runtime == nil {
		return nil
	}
	if runtime.ctx != nil && runtime.ctx.Err() == nil {
		return runtime.terminateOperationsWithFailure(cause, err, source)
	}
	return runtime.operations.TerminateLocal()
}

func (lanes *runtimeLanes) acceptSessionTerminal(message protocolsession.Message) error {
	if lanes.runtime.operations.Terminated() {
		return nil
	}
	direction, err := lanes.runtime.role.InboundDirection()
	if err == nil {
		err = protocolsession.ValidateKindDirection(direction, message.Kind())
	}
	if err != nil {
		return lanes.rejectInboundLocally(fmt.Errorf("%w: %w", protocolsession.ErrInboundRejected, err))
	}
	peerErr := protocolsession.NewPeerSessionTerminalError(message)
	_ = lanes.runtime.terminateOperationsIfLive(
		TerminationPeerTerminal, formatPumpError(peerErr), runtimeFailureSourceLanePump,
	)
	return peerErr
}

func (lanes *runtimeLanes) rejectInboundLocally(cause error) error {
	termErr := lanes.runtime.terminateOperationsIfLive(
		TerminationFailed, formatPumpError(cause), runtimeFailureSourceLanePump,
	)
	if termErr != nil && !errors.Is(termErr, protocolsession.ErrSessionTerminated) {
		return errors.Join(cause, fmt.Errorf("terminate rejected protocol session: %w", termErr))
	}
	return cause
}

func (lanes *runtimeLanes) terminateFatalPump(results ...laneRunResult) {
	cause := fatalLaneError(results...)
	if cause != nil && lanes.runtime.ctx.Err() == nil {
		trigger := TerminationFailed
		if errors.Is(cause, protocolsession.ErrPeerSessionTerminal) {
			trigger = TerminationPeerTerminal
		}
		lanes.runtime.terminateWithFailure(trigger, cause, runtimeFailureSourceLanePump)
	}
}

func formatPumpError(err error) error {
	return fmt.Errorf("pump failed: %w", err)
}

func fatalLaneError(results ...laneRunResult) error {
	for _, result := range results {
		if result.component != "pump" || result.err == nil || errors.Is(result.err, context.Canceled) {
			continue
		}
		return formatPumpError(result.err)
	}
	return nil
}
