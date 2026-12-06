package receiversession

import (
	"errors"
	"time"

	"github.com/windshare/windshare/core/session"
	"github.com/windshare/windshare/core/session/catalogflow"
	sessionobs "github.com/windshare/windshare/core/session/observation"
	"github.com/windshare/windshare/core/session/protocolsession"
)

// Local ownership alone cannot make a joined fault benign. The operation's
// immutable terminal diagnostics and the RPC evidence must both agree before a
// canceled wait can be observed as an ordinary end.
func receiverPeerProtocolOutcome(termination PeerTermination, cause sessionobs.ProtocolOperationCause) (sessionobs.ProtocolOperationStage, sessionobs.ProtocolOperationCause) {
	localStop := termination.Authority() == PeerTerminalAuthorityLocal &&
		termination.Severity() == PeerTerminalOperationOnly &&
		(termination.ConsequenceProvenance() == PeerProvenanceLocalExplicitStop ||
			termination.ConsequenceProvenance() == PeerProvenanceLocalAdmitted ||
			termination.ConsequenceProvenance() == PeerProvenanceLocalContextEnded)
	if !localStop {
		failure := sessionobs.ProtocolOperationCauseProtocolFailure
		switch {
		case termination.Severity() == PeerTerminalSessionUnavailable:
			failure = sessionobs.ProtocolOperationCauseRuntimeClosed
		case termination.ConsequenceProvenance() == PeerProvenanceRemoteOperationRetry:
			failure = sessionobs.ProtocolOperationCauseReplayWindow
		}
		cause = cause.Merge(failure)
	} else if termination.ConsequenceProvenance() == PeerProvenanceLocalAdmitted {
		cause = cause.Merge(sessionobs.ProtocolOperationCauseAdmitted)
	}
	for _, diagnostic := range termination.diagnostics.components[:termination.diagnostics.count] {
		component := sessionobs.ProtocolOperationCauseProtocolFailure
		switch diagnostic.Code() {
		case PeerDiagnosticContextCanceled:
			component = sessionobs.ProtocolOperationCauseCanceled
		case PeerDiagnosticOperationMissing:
			component = sessionobs.ProtocolOperationCauseOperationClosed
		case PeerDiagnosticRuntimeClosed:
			component = sessionobs.ProtocolOperationCauseRuntimeClosed
		case PeerDiagnosticOperationRetry:
			component = sessionobs.ProtocolOperationCauseReplayWindow
		}
		cause = cause.Merge(component)
	}
	if localStop && cause.IsLifecycle() {
		return sessionobs.ProtocolOperationReceiverEnded, cause
	}
	return sessionobs.ProtocolOperationReceiverFailed, cause
}

func (factory *Factory) observeHandshakeRootPreloadParseFailure(responseTime time.Duration, err error) {
	if factory.protocolObservations.IsZero() {
		return
	}
	var reason sessionobs.HandshakeRootPreloadFailureReason
	switch {
	case errors.Is(err, protocolsession.ErrServerHelloUnsolicitedPreload):
		reason = sessionobs.HandshakeRootPreloadFailureUnsolicited
	case errors.Is(err, protocolsession.ErrServerHelloPreloadLength):
		reason = sessionobs.HandshakeRootPreloadFailureInvalidLength
	default:
		return
	}
	factory.observeHandshakeRootPreloadFailure(
		protocolsession.ProtocolSessionID{}, session.LaneIdentity{},
		reason, 0, responseTime,
	)
}

func (factory *Factory) observeHandshakeRootPreloadSeedFailure(
	sessionID protocolsession.ProtocolSessionID,
	handshake receiverHandshake,
	err error,
) {
	if factory.protocolObservations.IsZero() {
		return
	}
	reason := sessionobs.HandshakeRootPreloadFailureCatalog
	if errors.Is(err, catalogflow.ErrClientBudget) || errors.Is(err, catalogflow.ErrClientClosed) {
		reason = sessionobs.HandshakeRootPreloadFailureBudget
	}
	factory.observeHandshakeRootPreloadFailure(
		sessionID, handshake.lane, reason, handshake.rootPreloadCiphertextBytes, handshake.responseTime,
	)
}

func (factory *Factory) observeHandshakeRootPreloadFailure(
	sessionID protocolsession.ProtocolSessionID,
	lane session.LaneIdentity,
	reason sessionobs.HandshakeRootPreloadFailureReason,
	ciphertextBytes uint32,
	responseTime time.Duration,
) {
	if factory.protocolObservations.IsZero() {
		return
	}
	factory.observeHandshakeRootPreload(sessionobs.HandshakeRootPreloadObserved{
		ProtocolSession: sessionID,
		Lane:            lane,
		Requested:       factory.rootPreloadPolicy.RequestsPreload(),
		Outcome:         sessionobs.HandshakeRootPreloadRejected,
		FailureReason:   reason,
		CiphertextBytes: ciphertextBytes,
		HandshakeRTT:    responseTime,
		HasHandshakeRTT: true,
	})
}

func (factory *Factory) observeHandshakeRootPreloadSuccess(
	sessionID protocolsession.ProtocolSessionID,
	handshake receiverHandshake,
	admitted bool,
) {
	if factory.protocolObservations.IsZero() {
		return
	}
	event := sessionobs.HandshakeRootPreloadObserved{
		ProtocolSession: sessionID,
		Lane:            handshake.lane,
		Requested:       handshake.requestedRootPreload,
		HandshakeRTT:    handshake.responseTime,
		HasHandshakeRTT: true,
	}
	switch {
	case admitted:
		event.Outcome = sessionobs.HandshakeRootPreloadAdmitted
		event.CiphertextBytes = handshake.rootPreloadCiphertextBytes
	case !handshake.requestedRootPreload:
		event.Outcome = sessionobs.HandshakeRootPreloadOmitted
		event.OmissionReason = sessionobs.HandshakeRootPreloadOmissionNotRequested
	default:
		event.Outcome = sessionobs.HandshakeRootPreloadOmitted
		event.OmissionReason = sessionobs.HandshakeRootPreloadOmissionSenderOmitted
	}
	factory.observeHandshakeRootPreload(event)
}

func (factory *Factory) observeHandshakeRootPreload(event sessionobs.HandshakeRootPreloadObserved) {
	if factory.protocolObservations.IsZero() {
		return
	}
	event.ObservedAtTime = factory.now()
	event.Role = protocolsession.RoleReceiver
	factory.protocolObservations.TryPublish(event)
}
