package receiversession

import sessionobs "github.com/windshare/windshare/core/session/observation"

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
