package v2peer

import (
	"context"
	"errors"
	"github.com/windshare/windshare/connectivity/socketauthority"

	transportwebrtc "github.com/windshare/windshare/transport/webrtc"

	"github.com/windshare/windshare/connectivity/v2signal"
	"github.com/windshare/windshare/core/session/protocolsession"

	"github.com/windshare/windshare/core/session"
)

func (attempt *peerAttempt) deliverFailure(
	ctx context.Context,
	result error,
	operationCanceled bool,
) error {
	if result == nil || operationCanceled || attempt.recorder.admitted() ||
		attempt.authenticatedSettlementBegan() || errors.Is(result, context.Canceled) {
		return result
	}
	code, message := peerFailure(result)
	failureContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), failureDeliveryTimeout)
	defer cancel()
	return errors.Join(result, attempt.config.session.FailPeerOperation(
		failureContext,
		attempt.config.operation,
		code,
		message,
	))
}

func peerFailure(err error) (uint16, string) {
	if rejected, ok := errors.AsType[*peerOperationRejection](err); ok {
		return rejected.code, rejected.message
	}
	switch {
	case errors.Is(err, socketauthority.ErrCapacity):
		return protocolsession.PeerOperationCodeCapacity, peerCapacityFailureMessage
	case errors.Is(err, ErrPeerNegotiationTimeout), errors.Is(err, ErrPeerResourcePreparationTimeout), errors.Is(err, ErrPeerAdmissionTimeout):
		return protocolsession.PeerOperationCodeTimeout, peerTimeoutFailureMessage
	case errors.Is(err, errCandidateLimit):
		return protocolsession.PeerOperationCodeCandidates, peerCandidateLimitMessage
	case errors.Is(err, errChannelAdmission):
		return protocolsession.PeerOperationCodeAdmission, peerAdmissionFailureMessage
	default:
		return protocolsession.PeerOperationCodeNegotiation, peerNegotiationFailureMessage
	}
}

func senderOperationAttemptFailure(code uint16, message string, cause error) SenderAttemptFailure {
	operation := &PeerOperationFailure{Code: code, Message: message}
	typedCode := typedPeerErrorForOperationCode(code)
	if errors.Is(cause, ErrAttemptCapacity) {
		typedCode = TypedPeerErrorBusy
	} else if isSenderSignalingContractFailure(cause) {
		typedCode = TypedPeerErrorSignaling
	}
	return SenderAttemptFailure{
		Scope: AttemptFailureScopeAttempt, TypedPeerErrorCode: typedCode,
		Message: message, Operation: operation,
	}
}

func attemptFailure(result, primary error, operationCanceled bool) (failure SenderAttemptFailure) {
	defer func() { failure.Termination = senderAttemptTermination(primary, operationCanceled) }()
	// Authenticated admission owns the decision even when the receiver cancels
	// its signaling operation while the rejected channel is still draining.
	if _, rejected := errors.AsType[*session.LaneRejectedError](primary); rejected {
		return SenderAttemptFailure{
			Scope: AttemptFailureScopeAttempt, TypedPeerErrorCode: TypedPeerErrorAdmission,
			Message: peerAdmissionFailureMessage,
		}
	}
	switch {
	case operationCanceled || errors.Is(primary, errAnswerDropped) || errors.Is(primary, errCandidateDropped):
		return senderAttemptCancelledFailure()
	case errors.Is(primary, socketauthority.ErrCapacity):
		return senderOperationAttemptFailure(protocolsession.PeerOperationCodeCapacity, peerCapacityFailureMessage, primary)
	case errors.Is(primary, ErrPeerResourcePreparationTimeout):
		return senderOperationAttemptFailure(protocolsession.PeerOperationCodeTimeout, peerTimeoutFailureMessage, primary)
	case errors.Is(primary, context.Canceled) || errors.Is(primary, context.DeadlineExceeded):
		return senderRuntimeStoppedFailure()
	case result != nil:
		code, message := peerFailure(result)
		return senderOperationAttemptFailure(code, message, primary)
	default:
		return SenderAttemptFailure{
			Scope: AttemptFailureScopeAttempt, TypedPeerErrorCode: TypedPeerErrorUnexpected,
			Message: peerUnexpectedFailureMessage,
		}
	}
}

// Classify the primary cause before cleanup errors are joined: teardown must
// not make a remote close appear to have been initiated by local cancellation.
func senderAttemptTermination(cause error, operationCanceled bool) SenderAttemptTermination {
	initiator, reason := "unknown", "unclassified"
	switch {
	case errors.Is(cause, socketauthority.ErrCapacity):
		initiator, reason = "local", "socket_capacity"
	case errors.Is(cause, ErrPeerResourcePreparationTimeout):
		initiator, reason = "local", "resource_preparation_timeout"
	case errors.Is(cause, ErrPeerAdmissionTimeout):
		initiator, reason = "local", "admission_timeout"
	case errors.Is(cause, ErrPeerNegotiationTimeout):
		initiator, reason = "local", "negotiation_timeout"
	case errors.Is(cause, transportwebrtc.ErrRemoteClosed):
		initiator, reason = "remote", "remote_closed"
	case operationCanceled:
		initiator, reason = "remote", "offer_canceled"
	case errors.Is(cause, context.Canceled), errors.Is(cause, context.DeadlineExceeded):
		initiator, reason = "local", "runtime_stopped"
	case errors.Is(cause, transportwebrtc.ErrTransport):
		reason = "transport_failure"
	case errors.Is(cause, errChannelAdmission):
		reason = "admission_failure"
	}
	if _, rejected := errors.AsType[*session.LaneRejectedError](cause); rejected {
		initiator, reason = "local", "lane_rejected"
	}
	return SenderAttemptTermination{Initiator: initiator, Cause: reason}
}

func senderAttemptCancelledFailure() SenderAttemptFailure {
	return SenderAttemptFailure{
		Scope: AttemptFailureScopeAttempt, TypedPeerErrorCode: TypedPeerErrorCancelled,
		Message: peerAttemptCancelledMessage,
	}
}

func senderRuntimeStoppedFailure() SenderAttemptFailure {
	return SenderAttemptFailure{
		Scope: AttemptFailureScopeSession, TypedPeerErrorCode: TypedPeerErrorStopped,
		Message: peerRuntimeStoppedMessage,
	}
}

func senderPathCapacityFailure() SenderAttemptFailure {
	return SenderAttemptFailure{
		Scope: AttemptFailureScopeAttempt, TypedPeerErrorCode: TypedPeerErrorStopped,
		Message: peerPathCapacityFailureMessage,
	}
}

func rejectionForEvent(event handlerEvent, cause error) *peerOperationRejection {
	if event.rejection != nil {
		return event.rejection
	}
	if errors.Is(cause, ErrPeerPathCapacity) || errors.Is(cause, ErrPeerPathRetired) {
		return &peerOperationRejection{code: protocolsession.PeerOperationCodePolicy, message: peerPathCapacityFailureMessage, cause: cause}
	}
	if event.kind == handlerCandidate {
		return &peerOperationRejection{
			code: protocolsession.PeerOperationCodeCandidates, message: peerCandidateFailureMessage, cause: cause,
		}
	}
	return &peerOperationRejection{
		code: protocolsession.PeerOperationCodeNegotiation, message: peerNegotiationFailureMessage, cause: cause,
	}
}

func offerBindingForEvent(event handlerEvent) *v2signal.Binding {
	if event.kind == handlerOffer && event.offer.Binding.Validate() == nil {
		binding := event.offer.Binding
		return &binding
	}
	if event.kind == handlerReject && event.offerBinding != nil && event.offerBinding.Validate() == nil {
		binding := *event.offerBinding
		return &binding
	}
	return nil
}

func (handler *senderHandler) rejectOperation(
	ctx context.Context,
	op protocolsession.Operation,
	rejection *peerOperationRejection,
	binding *v2signal.Binding,
) error {
	if rejection == nil {
		rejection = &peerOperationRejection{
			code:    protocolsession.PeerOperationCodeNegotiation,
			message: peerNegotiationFailureMessage,
			cause:   ErrNegotiation,
		}
	}
	handler.mu.Lock()
	attempt := handler.attempts[op.ID()]
	handler.mu.Unlock()
	if attempt != nil {
		attempt.stop(rejection)
	}
	claim := evidenceClaim{}
	if binding != nil {
		claim = handler.claimRejectedOffer(op.ID(), *binding)
		if claim.acquired {
			failure := senderOperationAttemptFailure(rejection.code, rejection.message, rejection)
			if claim.capacity {
				failure = senderPathCapacityFailure()
			}
			handler.emitRejectedOfferTerminal(*binding, failure)
		}
	}
	if claim.capacity {
		handler.factory.reportDiagnostic(PeerDiagnosticSenderAttempt, PeerDiagnosticPathCapacity)
	}
	failureContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), failureDeliveryTimeout)
	err := handler.session.FailPeerOperation(
		failureContext, op, rejection.code, rejection.message,
	)
	cancel()
	// Backstop local slot release when FailPeerOperation could not reach
	// outbound SendOperationError (for example missing peer binding metadata).
	handler.session.RetirePeerOperation(op)
	if err != nil {
		handler.factory.reportDiagnostic(PeerDiagnosticSenderAttempt, PeerDiagnosticCleanupResidue)
	}
	return nil
}

func isSenderSignalingContractFailure(err error) bool {
	return errors.Is(err, ErrProtocol) || errors.Is(err, v2signal.ErrInvalidSignal) ||
		errors.Is(err, v2signal.ErrNonCanonicalSignal) || errors.Is(err, v2signal.ErrSignalBinding)
}

func (handler *senderHandler) terminalizeUnstartedOffer(
	event handlerEvent,
	failure SenderAttemptFailure,
) error {
	binding := offerBindingForEvent(event)
	if binding == nil {
		return nil
	}
	claim := handler.claimRejectedOffer(event.op.ID(), *binding)
	if claim.acquired {
		if claim.capacity {
			failure = senderPathCapacityFailure()
		}
		handler.emitRejectedOfferTerminal(*binding, failure)
	}
	if claim.capacity {
		handler.factory.reportDiagnostic(PeerDiagnosticSenderAttempt, PeerDiagnosticPathCapacity)
	}
	return nil
}

func (handler *senderHandler) emitUnstartedOfferTerminal(
	event handlerEvent,
	failure SenderAttemptFailure,
) {
	binding := offerBindingForEvent(event)
	if binding != nil {
		handler.emitRejectedOfferTerminal(*binding, failure)
	}
}

func (handler *senderHandler) emitRejectedOfferTerminal(
	binding v2signal.Binding,
	failure SenderAttemptFailure,
) {
	recorder := newSenderAttemptRecorder(handler.factory, handler.session.ProtocolSessionID(), binding)
	recorder.begin()
	recorder.fail(failure)
}

func (handler *senderHandler) unstartedOfferFailure() SenderAttemptFailure {
	handler.mu.Lock()
	runtimeStopped := handler.stopping ||
		(handler.runtimeContext != nil && handler.runtimeContext.Err() != nil)
	handler.mu.Unlock()
	if runtimeStopped {
		return senderRuntimeStoppedFailure()
	}
	return senderAttemptCancelledFailure()
}
