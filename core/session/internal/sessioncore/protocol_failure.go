package sessioncore

import (
	"context"
	"errors"
	"reflect"

	"github.com/windshare/windshare/core/content"
	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/contentflow"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

const maxPeerStoppingErrorDepth = 64

func RevisionOperationCause(code uint16) (error, bool) {
	switch code {
	case contentflow.RevisionCodeStale:
		return content.ErrRevisionStale, true
	case contentflow.RevisionCodeNotFound:
		return content.ErrRevisionNotFound, true
	case contentflow.RevisionCodeUnreadable:
		return content.ErrRevisionUnreadable, true
	case contentflow.RevisionCodeUnsupportedStability:
		return content.ErrUnsupportedStability, true
	case contentflow.RevisionCodeQuota:
		return content.ErrQuotaExceeded, true
	case contentflow.RevisionCodeLeaseExpired:
		return content.ErrLeaseExpired, true
	case contentflow.RevisionCodeDrift:
		return content.ErrRevisionDrift, true
	case contentflow.RevisionCodeInvalidLease:
		return content.ErrInvalidLease, true
	case contentflow.RevisionCodeBusy:
		return content.ErrSourceBusy, true
	default:
		return nil, false
	}
}

func RequestProvenNotDelivered(err error) bool {
	return protocolsession.IsNotSent(err)
}

// rpcDeliveryWrapper attaches a delivery sentinel as a single-child wrapper
// instead of an errors.Join sibling so downstream classifiers peel pure benign
// cancellations cleanly while still retaining genuine sibling faults.
type rpcDeliveryWrapper struct {
	sentinel error
	cause    error
}

func (w *rpcDeliveryWrapper) Error() string {
	return w.sentinel.Error() + ": " + w.cause.Error()
}

func (w *rpcDeliveryWrapper) Unwrap() error { return w.cause }

func (w *rpcDeliveryWrapper) Is(target error) bool {
	return target == w.sentinel
}

func joinNonNilErrors(errs ...error) error {
	var single error
	var multiple []error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if single == nil && len(multiple) == 0 {
			single = err
			continue
		}
		if len(multiple) == 0 {
			multiple = append(multiple, single, err)
			single = nil
			continue
		}
		multiple = append(multiple, err)
	}
	if len(multiple) > 0 {
		return errors.Join(multiple...)
	}
	return single
}

func rpcDeliveryError(runtime *Runtime, notDelivered error, cause error, runtimeClosed bool) error {
	if runtimeClosed {
		cause = joinNonNilErrors(cause, session.ErrRuntimeClosed, runtime.Err())
	}
	if cause == nil {
		return notDelivered
	}
	return &rpcDeliveryWrapper{sentinel: notDelivered, cause: cause}
}

func rpcUncertainDeliveryError(runtime *Runtime, notDelivered error, cause error, runtimeClosed bool) error {
	if runtimeClosed {
		cause = joinNonNilErrors(cause, session.ErrRuntimeClosed, runtime.Err())
	}
	cause = protocolsession.MarkSendUncertain(cause)
	if cause == nil {
		return protocolsession.MarkSendUncertain(notDelivered)
	}
	return &rpcDeliveryWrapper{sentinel: notDelivered, cause: cause}
}

// NormalizePeerStoppingError collapses expected runtime-shutdown wakeups,
// delivery wrappers, and cleanup errors whose leaves are exclusively
// runtime-shutdown sentinels and runtimeErr into canonical
// session.ErrRuntimeClosed, while preserving protocolsession send-evidence
// markers (MarkSendUncertain / MarkNotSent). Unknown single-child wrappers,
// semantic fault boundaries, context.Canceled, and unrelated sibling errors
// are left untouched so real failures remain fail-closed.
func NormalizePeerStoppingError(err, runtimeErr error) error {
	if err == nil {
		return nil
	}
	onlyShutdown, sawShutdown := classifyPeerStoppingError(err, runtimeErr, 0)
	if !onlyShutdown || !sawShutdown {
		return err
	}
	if protocolsession.IsSendUncertain(err) {
		return protocolsession.MarkSendUncertain(session.ErrRuntimeClosed)
	}
	if protocolsession.IsNotSent(err) {
		return protocolsession.MarkNotSent(session.ErrRuntimeClosed)
	}
	return session.ErrRuntimeClosed
}

func classifyPeerStoppingError(err, runtimeErr error, depth int) (onlyShutdown bool, sawShutdown bool) {
	if err == nil || depth >= maxPeerStoppingErrorDepth {
		return false, false
	}
	if val := reflect.ValueOf(err); val.Kind() == reflect.Pointer && val.IsNil() {
		return false, false
	}
	// Pointer sentinels (*errors.errorString) never panic under == in Go even
	// when err has an uncomparable dynamic type.
	switch err { //nolint:errorlint // Match exact node during bounded known-wrapper traversal.
	case session.ErrRuntimeClosed,
		session.ErrOperationMissing,
		protocolsession.ErrSessionTerminated,
		protocolsession.ErrWriterStopped,
		protocolsession.ErrWriterTerminal:
		return true, true
	}
	if runtimeErr != nil && isExactError(err, runtimeErr) {
		return true, false
	}
	// Unwrap only internal delivery and send-evidence wrappers that sessioncore
	// owns; arbitrary single-child wrappers fail closed.
	if wrapper, ok := err.(*rpcDeliveryWrapper); ok { //nolint:errorlint // Exact wrapper inspection.
		return classifyPeerStoppingError(wrapper.cause, runtimeErr, depth+1)
	}
	if inner, ok := protocolsession.UnwrapSendMarker(err); ok {
		return classifyPeerStoppingError(inner, runtimeErr, depth+1)
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		children := multi.Unwrap()
		if len(children) == 0 {
			return false, false
		}
		hasNonNil := false
		for _, child := range children {
			if child == nil {
				continue
			}
			hasNonNil = true
			childOnly, childSaw := classifyPeerStoppingError(child, runtimeErr, depth+1)
			if !childOnly {
				return false, false
			}
			sawShutdown = sawShutdown || childSaw
		}
		return hasNonNil, sawShutdown
	}
	return false, false
}

func isExactError(err, target error) bool {
	errVal, targetVal := reflect.ValueOf(err), reflect.ValueOf(target)
	return errVal.IsValid() && targetVal.IsValid() &&
		errVal.Type() == targetVal.Type() &&
		errVal.Comparable() && errVal.Equal(targetVal)
}

func (runtime *Runtime) failRPCOperationAuthority() error {
	_ = runtime.operations.TerminateLocal()
	runtime.terminateRuntimeFailed(errRPCOperationAuthority)
	return errRPCOperationAuthority
}

func (runtime *Runtime) reconcileLocalCancel(id protocolsession.OperationID) (bool, error) {
	transitioned, err := runtime.operations.CancelOperation(id)
	if err == nil {
		return transitioned, nil
	}
	_ = runtime.operations.TerminateLocal()
	runtime.terminateRuntimeFailed(err)
	return false, err
}

func protocolOperationCause(err error) sessionobs.ProtocolOperationCause {
	switch wrapped := err.(type) { //nolint:errorlint // Inspect one node at a time so every joined fault is classified.
	case interface{ Unwrap() []error }:
		cause := sessionobs.ProtocolOperationCauseNone
		for _, component := range wrapped.Unwrap() {
			cause = cause.Merge(protocolOperationCause(component))
		}
		if cause != sessionobs.ProtocolOperationCauseNone {
			return cause
		}
	case interface{ Unwrap() error }:
		if inner := wrapped.Unwrap(); inner != nil {
			return protocolOperationCause(inner)
		}
	}
	switch {
	case err == nil:
		return sessionobs.ProtocolOperationCauseNone
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, contentflow.ErrFragmentInactivity),
		errors.Is(err, contentflow.ErrBlockResponseInactivity):
		return sessionobs.ProtocolOperationCauseDeadline
	case err == context.Canceled: //nolint:errorlint // Only the canonical leaf proves an ordinary canceled wait.
		return sessionobs.ProtocolOperationCauseCanceled
	case errors.Is(err, session.ErrRuntimeClosed):
		return sessionobs.ProtocolOperationCauseRuntimeClosed
	case errors.Is(err, ErrLaneUnavailable):
		return sessionobs.ProtocolOperationCauseLaneUnavailable
	case errors.Is(err, ErrOperationRetry):
		return sessionobs.ProtocolOperationCauseReplayWindow
	case errors.Is(err, protocolsession.ErrWriterStopped):
		return sessionobs.ProtocolOperationCauseWriterStopped
	case err == session.ErrOperationMissing: //nolint:errorlint // An opaque Is match cannot prove that this operation ended.
		return sessionobs.ProtocolOperationCauseOperationClosed
	default:
		return sessionobs.ProtocolOperationCauseProtocolFailure
	}
}
